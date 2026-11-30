package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/simonellefsen/klub-lotto/internal/browser"
	"github.com/simonellefsen/klub-lotto/internal/config"
	"github.com/simonellefsen/klub-lotto/internal/klublotto"
	"github.com/simonellefsen/klub-lotto/internal/llm"
	"github.com/simonellefsen/klub-lotto/internal/store"
)

// krydsordDictFixMaxLen is the longest learned-dictionary answer we trust enough
// to PRE-FIX on the grid as a hard crossing constraint. At or below it (1-3
// letters) a single learned answer is reliably unambiguous; above it, a single
// learned answer is treated as a candidate only — the same clue can map to a
// different long word, and fixing a wrong one poisons every crossing.
const krydsordDictFixMaxLen = 3

func runKrydsord(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("krydsord", flag.ContinueOnError)
	dryRun := fs.Bool("dry-run", false, "extract board/API artifacts + solve, but do not submit (note: bare 'krydsord' does real submit+credit by design; use this to guard; differs from sudoku/ord* siblings where bare is always dry)")
	submitFlag := fs.Bool("submit", false, "submit the solved grid (via API save + Tjek løsning on parent)")
	gridPath := fs.String("grid", "", "validate a proposed Krydsord grid from JSON or text")
	partialGrid := fs.Bool("partial", false, "allow _/space unknowns when validating --grid")
	graphOnly := fs.Bool("graph", false, "stage 1 only: ask the vision LLM to deconstruct the crossword into a clue graph (JSON) and exit — does not solve or submit")
	verifyGraph := fs.Bool("verify", true, "with --graph: run a second vision pass that re-checks each clue's length and direction against the image and corrects them")
	solveOnly := fs.Bool("solve", false, "stage 2: deconstruct (or load --graph-file) then solve every clue via the reasoning model using computed crossings; prints answers, does not submit")
	graphFile := fs.String("graph-file", "", "path to a stage-1 clue-graph JSON to solve (with --solve); if empty, --solve deconstructs fresh via vision")
	solutionFile := fs.String("solution-file", "", "with --solve: load answers from this saved solution JSON instead of calling the LLM (e.g. to re-submit a trusted solve)")
	learnFlag := fs.Bool("learn", false, "with --solve: merge this run's clue→answer pairs into the learned dictionary (wiki/concepts/krydsord-clues.json)")
	providerFlag := fs.String("provider", "", "word provider for clue candidates: gemini|openai|xai|anthropic|openrouter")
	headlessFlag := fs.Bool("headless", false, "force headless browser")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := loadConfig()
	if err != nil {
		return err
	}

	// ── Stage 2/3: solve from a validated graph; optionally submit ────────────────
	// Solve is offline (no browser). --submit fills the solved grid onto
	// danskespil.dk, so we open a browser only in that case.
	if *solveOnly {
		var sbr *browser.Client
		if *submitFlag {
			sbr = gameBrowser(cfg, *headlessFlag)
			restartHeadedSession(ctx, sbr)
		}
		return solveKrydsord(ctx, cfg, sbr, *graphFile, *solutionFile, *providerFlag, *learnFlag, *dryRun, *submitFlag)
	}

	br := gameBrowser(cfg, *headlessFlag)
	restartHeadedSession(ctx, br)

	fmt.Println("[1/4] opening Dagens Krydsord...")
	openCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	err = openGameWithLogin(openCtx, br, cfg, klublotto.OpenKrydsord)
	curURL, _ := br.URL(openCtx)
	cancel()
	if err != nil {
		return err
	}
	fmt.Println("       at:", curURL)

	// ── Stage 1: deconstruct the crossword into a clue graph (no solving) ─────────
	// Pure vision on the board as rendered on the danskespil.dk PARENT page — we do
	// NOT call the krydsord.dk iframe API (that's only needed for the structural
	// mask/solve), so stage 1 never leaves danskespil.dk.
	if *graphOnly {
		return deconstructKrydsord(ctx, cfg, br, *verifyGraph)
	}

	fmt.Println("[2/4] extracting iframe API data...")
	extractCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	data, err := klublotto.ExtractKrydsordData(extractCtx, br)
	cancel()
	if err != nil {
		return err
	}

	fmt.Println("[3/4] building grid slots...")
	slots := klublotto.BuildKrydsordSlots(data)
	art, err := klublotto.SaveKrydsordArtifacts(cfg.DataDir, data, slots)
	if err != nil {
		return err
	}
	fmt.Printf("Title: %s\n", data.Title)
	fmt.Printf("Dimensions: %dx%d\n", data.CellCountX, data.CellCountY)
	fmt.Printf("Puzzle ID: %s; crossword ID: %s\n", data.PuzzleID, data.CrosswordID)
	fmt.Println()
	fmt.Println("== Mask ==")
	fmt.Println(klublotto.FormatKrydsordMask(data))
	fmt.Println()
	fmt.Println("== Current User Grid ==")
	fmt.Println(klublotto.FormatKrydsordUserGrid(data))
	fmt.Println()
	fmt.Printf("Slots: %d contiguous answer runs (%d across, %d down)\n", len(slots), countKrydsordSlots(slots, "across"), countKrydsordSlots(slots, "down"))
	fmt.Println("Artifacts:")
	fmt.Println("- API:", art.APIPath)
	fmt.Println("- board image:", art.ImagePath)
	fmt.Println("- mask:", art.MaskPath)
	fmt.Println("- slots:", art.SlotsPath)

	// Load board image bytes (for vision OCR of clues, and debug).
	imgBytes, _ := os.ReadFile(art.ImagePath)
	if len(imgBytes) == 0 && data.Image != "" {
		img := data.Image
		if i := strings.Index(img, ","); strings.HasPrefix(img, "data:") && i >= 0 {
			img = img[i+1:]
		}
		if dec, decErr := base64.StdEncoding.DecodeString(img); decErr == nil {
			imgBytes = dec
		}
	}

	solvedGrid := []string{}
	// solveClues carries the vision-extracted clues (slot id + clue text) out of the
	// solve branch so we can auto-learn clue→answer mappings after a confirmed submit.
	var solveClues []klublotto.KrydsordClue
	// Kept from the solve so a rejected submission can be re-assembled without
	// redoing vision + candidate generation.
	var solveCands map[string][]klublotto.WordCandidate
	var solveAllClues []string
	if strings.TrimSpace(*gridPath) != "" {
		fmt.Println()
		fmt.Println("[grid] validating proposed grid:", *gridPath)
		raw, err := os.ReadFile(*gridPath)
		if err != nil {
			return fmt.Errorf("read Krydsord grid %s: %w", *gridPath, err)
		}
		grid, err := klublotto.ParseKrydsordGrid(string(raw))
		if err != nil {
			return err
		}
		check := klublotto.ValidateKrydsordAnswerGrid(data, grid)
		if *partialGrid {
			check = klublotto.ValidateKrydsordPartialGrid(data, grid)
		}
		fmt.Printf("Grid check: ok=%v filled=%d/%d answer-cells=%d\n", check.OK, check.FilledN, check.AnswerN, check.AnswerN)
		for _, err := range check.Errors {
			fmt.Println("-", err)
		}
		if !check.OK {
			return fmt.Errorf("Krydsord grid validation failed")
		}
		fmt.Println()
		fmt.Println("== Proposed Grid ==")
		for _, row := range grid {
			fmt.Println(row)
		}
		_ = saveDebug(cfg.DataDir, "krydsord-proposed-grid.txt", strings.Join(grid, "\n")+"\n")
		solvedGrid = grid
	} else {
		// Real solve path (no dry-run simulation): vision OCR clues from board image + mask/slots,
		// per-slot word candidates via configured word provider, then LLM assembly of full consistent grid.
		fmt.Println("[3.5/4] extracting clues from board image via vision...")
		// Same provider selection as the graph step, so OPENROUTER_VISION_MODEL
		// overrides the default (e.g. OPENROUTER_VISION_MODEL=~google/gemini-pro-latest).
		ac, _ := krydsordVisionProvider(cfg)
		// Reuse a previous run's vision clues for this exact puzzle (keyed by
		// crossword id) so a restart — e.g. after the assembler times out — skips the
		// slow OCR and jumps straight to [3.6/4]. Delete the cache file to force a
		// fresh read.
		cachedClues, cluesCached := klublotto.LoadKrydsordClueCache(cfg.DataDir, data.CrosswordID)
		if cluesCached {
			if !promptYesNo(fmt.Sprintf("       Found cached vision clues for crossword %s (%d clues). Use the cache and skip vision OCR?", data.CrosswordID, len(cachedClues)), true) {
				fmt.Println("       re-reading clues via vision (the cache will be overwritten)...")
				cluesCached, cachedClues = false, nil
			}
		}
		if ac == nil && !cluesCached {
			fmt.Println("       WARNING: no vision API key (GEMINI_API_KEY or ANTHROPIC_API_KEY); vision-based clue OCR unavailable.")
			if !*dryRun {
				return fmt.Errorf("GEMINI_API_KEY or ANTHROPIC_API_KEY is required for real `krydsord` solve+submit (use --dry-run to extract only, or --grid <file> to validate/supply a grid)")
			}
			fmt.Println("       (dry-run: skipping auto-solve; full grid solve would require ANTHROPIC + word provider keys)")
			// solvedGrid stays [], later code will print dry note. --grid branch above already handled debug case.
		} else {
			var clues []klublotto.KrydsordClue
			if cluesCached {
				clues = cachedClues
				fmt.Printf("       reusing %d cached clues for crossword %s — skipping vision OCR (delete %s to force a fresh read)\n",
					len(clues), data.CrosswordID, klublotto.KrydsordClueCachePath(cfg.DataDir, data.CrosswordID))
			} else {
				if n, ok := ac.(interface{ Name() string }); ok {
					fmt.Printf("       vision model: %s\n", n.Name())
				}
				var verr error
				clues, verr = klublotto.ExtractKrydsordClues(ctx, data, imgBytes, ac)
				if verr != nil {
					// Do not hard-fail the whole run on vision problems (common with haiku or truncated responses on complex boards).
					// Log warning, ensure the raw is saved for post-mortem, and continue with whatever partial/empty clues we got.
					// The mask is always authoritative for the assembler.
					fmt.Printf("       WARNING: vision clue extraction had issues (%v). Raw saved to krydsord-vision-raw.txt. Will continue with %d clues (assembler uses mask + crossings primarily).\n", verr, len(clues))
				}
				// Copy the /tmp debug raw (written by Extract) into the normal artifacts dir for this run
				// so it sits next to krydsord-board-*.jpg etc. Easy to retrieve even in k8s.
				if b, rerr := os.ReadFile(filepath.Join(os.TempDir(), "krydsord-vision-raw.txt")); rerr == nil && len(b) > 0 {
					_ = os.WriteFile(filepath.Join(cfg.DataDir, "krydsord-vision-raw.txt"), b, 0o644)
				}
				// Cache the clues so a restart on this same puzzle reuses them —
				// but ONLY when coverage is complete. Caching a partial read would
				// pin the missing clues (e.g. a dropped BEGÆRET) for the rest of the
				// day; a re-run then re-reads and can recover them.
				covered, total := klublotto.KrydsordClueCoverage(data, clues)
				if covered < total {
					fmt.Printf("       clue coverage %d/%d — NOT caching (a re-run will re-read the missed cells)\n", covered, total)
				} else if err := klublotto.SaveKrydsordClueCache(cfg.DataDir, data.CrosswordID, clues); err == nil && len(clues) > 0 {
					fmt.Printf("       cached %d clues (coverage %d/%d) to %s for reuse on restart\n", len(clues), covered, total, klublotto.KrydsordClueCachePath(cfg.DataDir, data.CrosswordID))
				}
			}
			fmt.Printf("       %d clues extracted\n", len(clues))
			for _, cl := range clues {
				tag := ""
				if cl.IsImage {
					tag = " [image]"
				}
				fmt.Printf("       %s %s (%d): %s%s\n", cl.SlotID, cl.Direction, cl.Length, cl.Clue, tag)
			}

			if len(clues) == 0 && !*dryRun {
				return fmt.Errorf("vision extracted 0 clues (see krydsord-vision-raw.txt for the model response). Cannot reliably solve without clues; use --grid <file> with a correct filled grid (validated against the live mask), or --dry-run")
			}

			fmt.Println("[3.6/4] asking word provider for Danish candidates per clue...")
			if sp, perr := wordProvider(cfg, *providerFlag); perr == nil {
				if n, ok := sp.(interface{ Name() string }); ok {
					fmt.Printf("       solve/word model: %s (used for candidates + grid assembly)\n", n.Name())
				}
			}
			slotCands := map[string][]klublotto.WordCandidate{}

			// 1) Seed answers from our learned dictionary FIRST. A clue with a SINGLE
			// valid answer of the right length AND that length ≤ krydsordDictFixMaxLen
			// is treated as FIXED — pre-placed on the grid as a crossing constraint
			// (e.g. URAN=U → A1 reads __U______, ILT=O → D1 _______O__). We only fix
			// SHORT words because they're reliably unambiguous: 1-3 letter answers are
			// almost always abbreviations / function words / fixed forms (ILT→O, ASA,
			// SUT, SMS). A LONGER single match is NOT fixed — the same Danish clue can
			// have a different long answer than the one we happened to learn (REDSKAB →
			// LOMMEKNIV vs SAV vs …), and fixing a wrong long word poisons every
			// crossing. Longer matches (and clues with several valid answers, e.g.
			// STÆVNE → OL/EM/NM/VM) are seeded as candidates only; the crossings + LLM
			// decide which fits. These curated candidates also skip the LLM per slot.
			dictPath := filepath.Join(wikiRoot(), "concepts", "krydsord-clues.json")
			dict := klublotto.LoadKrydsordDict(dictPath)
			knownAnswers := map[string]string{}
			seeded := 0
			for _, cl := range clues {
				if cl.Clue == "" {
					continue
				}
				var matching []string
				for _, ans := range dict.Lookup(klublotto.WithImageMarker(cl.Clue, cl.IsImage)) {
					ans = klublotto.NormalizeDanishLetters(ans)
					if len([]rune(ans)) == cl.Length {
						matching = append(matching, ans)
					}
				}
				if len(matching) == 0 {
					continue
				}
				for _, ans := range matching {
					slotCands[cl.SlotID] = append(slotCands[cl.SlotID], klublotto.WordCandidate{Answer: ans, Confidence: "high", Rationale: "learned dictionary"})
					seeded++
				}
				if len(matching) == 1 && len([]rune(matching[0])) <= krydsordDictFixMaxLen {
					knownAnswers[cl.SlotID] = matching[0] // short + unambiguous → fix as a crossing constraint
				}
			}
			if seeded > 0 {
				fmt.Printf("       seeded %d candidate(s) from the learned dictionary (%s); %d slot(s) fixed as crossing constraints\n", seeded, dictPath, len(knownAnswers))
			}

			// 2) Ask the word provider — in ONE batch call — for candidates for every
			// clue we DON'T already know from the dictionary. Image clues are phrased
			// as "an image of a X" so the model treats them as picture clues (see
			// BuildKrydsordBatchPrompt). On failure we do NOT fan out to ~45 per-clue
			// calls (that fan-out is what made this step take many minutes) — the
			// assembler still receives every clue text + the dictionary patterns and
			// can solve without per-slot candidates.
			batchClues := []klublotto.KrydsordBatchClue{}
			want := map[string]int{}
			for _, cl := range clues {
				if cl.Clue == "" || len(slotCands[cl.SlotID]) > 0 {
					continue // no clue text, or already covered by dictionary candidates
				}
				batchClues = append(batchClues, klublotto.KrydsordBatchClue{SlotID: cl.SlotID, Clue: cl.Clue, Length: cl.Length, IsImage: cl.IsImage})
				want[cl.SlotID] = cl.Length
			}
			if len(batchClues) > 0 {
				bp := klublotto.BuildKrydsordBatchPrompt(batchClues)
				if raw, berr := wordCandidatesRawJSON(ctx, cfg, *providerFlag, bp); berr != nil {
					fmt.Printf("       batch candidate call failed (%v) — assembling from clue texts + dictionary patterns only\n", berr)
				} else if m, perr := klublotto.ParseKrydsordBatchCandidates(raw, want); perr != nil {
					fmt.Printf("       batch candidate parse failed (%v) — assembling from clue texts + dictionary patterns only\n", perr)
				} else {
					for id, cs := range m {
						slotCands[id] = append(slotCands[id], cs...) // dict answer (if any) stays first
					}
					fmt.Printf("       batch: candidates for %d/%d remaining clues in a single call\n", len(m), len(batchClues))
				}
			}

			fmt.Println("[3.7/4] asking provider to assemble full consistent grid...")
			// Collect all unique clue texts (even if mapping to slots was imperfect) so the assembler LLM
			// has the full set of visible clues and can re-assign based on the mask + crossings.
			allClueTexts := []string{}
			seen := map[string]bool{}
			for _, cl := range clues {
				if cl.Clue != "" && !seen[cl.Clue] {
					seen[cl.Clue] = true
					allClueTexts = append(allClueTexts, cl.Clue)
				}
			}
			grid, err := assembleKrydsordSolutionGrid(ctx, cfg, *providerFlag, data, clues, slotCands, allClueTexts, knownAnswers, nil)
			if err != nil {
				return fmt.Errorf("solve krydsord: %w", err)
			}
			solveClues = clues // remember for post-submit auto-learn
			solveCands = slotCands
			solveAllClues = allClueTexts
			solvedGrid = grid
			_ = saveDebug(cfg.DataDir, "krydsord-solution.txt", strings.Join(solvedGrid, "\n")+"\n")
			fmt.Println()
			fmt.Println("== Solved Grid ==")
			for _, row := range solvedGrid {
				fmt.Println(row)
			}
		}
	}

	// submit guard: per task "do not try to do a dry-run" + "real solve + submission", bare `krydsord` (no flags) performs real submit after full grid (vision+cands+assemble).
	// This diverges from sudoku (`*submitFlag && !*dryRun`) and ord* (similar) where bare command is always a dry-run unless --submit is explicit.
	// --dry-run still safely guards the final submit click (and Makefile plain target now passes --submit explicitly, like sudoku:).
	// --submit can force even with --dry-run; --grid bypasses auto-solve for debug.
	submit := *submitFlag || (!*dryRun)
	if len(solvedGrid) == 0 {
		fmt.Println("[4/4] no full answer grid; nothing to submit.")
		return nil
	}
	if !submit {
		fmt.Println("[4/4] dry run — not submitting.")
		return nil
	}

	fmt.Println("[4/4] submitting through parent page...")
	submitCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	err = submitKrydsord(submitCtx, br, cfg.DataDir, data, solvedGrid)
	cancel()

	// A rejection used to end the run. But a rejected grid is usually a few wrong
	// words in an otherwise right solution (2026-10-18: D14 Redskaber=SILE, D21
	// Vinterfænomen=ISNAP, A14 Ilingen=GISEN — two of them not even words), and
	// Danske Spil accepts another "Tjek løsning". So review the answers, ban the
	// ones that are wrong, re-assemble around the rest, and resubmit.
	banned := map[string]map[string]bool{}
	for retry := 1; retry <= krydsordRejectRetries && errors.Is(err, errKrydsordNotSolved) && len(solveClues) > 0; retry++ {
		fmt.Printf("\n[retry %d/%d] grid rejected — reviewing answers for words that are wrong...\n", retry, krydsordRejectRetries)
		answers := krydsordSlotAnswers(data, solvedGrid)
		suspects := reviewKrydsordAnswers(ctx, cfg, *providerFlag, solveClues, answers)
		if len(suspects) == 0 {
			fmt.Println("       review found nothing to change — giving up")
			break
		}
		// Ban the suspects and offer the reviewer's alternatives; pin everything
		// else as a crossing constraint. A pinned answer that turns out to conflict
		// is dropped by the assembler's existing conflict handling, so a wrong word
		// the review missed can still move.
		known := map[string]string{}
		for id, a := range answers {
			if _, bad := suspects[id]; !bad {
				known[id] = a
			}
		}
		for id, alts := range suspects {
			if banned[id] == nil {
				banned[id] = map[string]bool{}
			}
			banned[id][answers[id]] = true
			var keep []klublotto.WordCandidate
			for _, alt := range alts {
				keep = append(keep, klublotto.WordCandidate{Answer: klublotto.NormalizeDanishLetters(alt), Confidence: "medium", Rationale: "answer review"})
			}
			for _, c := range solveCands[id] {
				if !banned[id][klublotto.NormalizeDanishLetters(c.Answer)] {
					keep = append(keep, c)
				}
			}
			solveCands[id] = keep
		}
		grid, aerr := assembleKrydsordSolutionGrid(ctx, cfg, *providerFlag, data, solveClues, solveCands, solveAllClues, known, banned)
		if aerr != nil {
			fmt.Printf("       re-assembly failed: %v\n", aerr)
			break
		}
		solvedGrid = grid
		_ = saveDebug(cfg.DataDir, "krydsord-solution.txt", strings.Join(solvedGrid, "\n")+"\n")
		fmt.Println("== Revised Grid ==")
		for _, row := range solvedGrid {
			fmt.Println(row)
		}
		fmt.Println("       resubmitting...")
		submitCtx, cancel = context.WithTimeout(ctx, 3*time.Minute)
		err = submitKrydsord(submitCtx, br, cfg.DataDir, data, solvedGrid)
		cancel()
	}
	if err != nil {
		snap, _ := br.Snapshot(ctx)
		_ = saveDebug(cfg.DataDir, "krydsord-submit-fail.txt", snap)
		if errors.Is(err, errKrydsordNotSolved) {
			// Wrong solution rejected by the vendor — record the loss and exit cleanly
			// (like an Ordknuden loss) instead of a hard error.
			return recordKrydsordFailure(ctx, cfg, solvedGrid, art.ImagePath, wordModelLabel(cfg, *providerFlag), "Tofaset clues OCR + LLM-kandidater + konsistent gitter.")
		}
		return err
	}
	shot := filepath.Join(cfg.DataDir, "krydsord-result-"+time.Now().UTC().Format("20060102-150405")+".png")
	_ = br.Screenshot(ctx, shot)

	// Auto-learn: the submit confirmed the solution is correct (submitKrydsord only
	// returns nil on a success banner), so record every clue→answer mapping into the
	// learned dictionary for future puzzles. Each slot's verified answer is read
	// straight from the solved grid; dict.Add de-dupes and accumulates alternatives
	// (so STÆVNE gains EM alongside OL, BLOMSTRE gains today's answer, etc.).
	//
	// The --grid path doesn't vision-extract clues (solveClues is empty), so fall
	// back to this puzzle's cached clues so a supplied-grid submit still learns.
	if len(solveClues) == 0 {
		if cached, ok := klublotto.LoadKrydsordClueCache(cfg.DataDir, data.CrosswordID); ok {
			solveClues = cached
			fmt.Printf("       [learn] using %d cached clues for crossword %s\n", len(cached), data.CrosswordID)
		}
	}
	if len(solveClues) > 0 {
		dictPath := filepath.Join(wikiRoot(), "concepts", "krydsord-clues.json")
		dict := klublotto.LoadKrydsordDict(dictPath)
		slots := klublotto.BuildKrydsordSlots(data)
		slotByID := map[string]klublotto.KrydsordSlot{}
		for _, s := range slots {
			slotByID[s.ID] = s
		}
		added := 0
		for _, cl := range solveClues {
			if strings.TrimSpace(cl.Clue) == "" {
				continue
			}
			s, ok := slotByID[cl.SlotID]
			if !ok {
				continue
			}
			var ans []rune
			for _, cell := range s.Cells {
				if cell.Row-1 < 0 || cell.Row-1 >= len(solvedGrid) {
					continue
				}
				row := []rune(solvedGrid[cell.Row-1])
				if cell.Col-1 >= 0 && cell.Col-1 < len(row) {
					ans = append(ans, row[cell.Col-1])
				}
			}
			if len(ans) != s.Length {
				continue
			}
			if dict.Add(klublotto.WithImageMarker(cl.Clue, cl.IsImage), string(ans)) {
				added++
			}
		}
		if added > 0 {
			if serr := dict.Save(dictPath); serr != nil {
				fmt.Printf("       [learn] failed to save dictionary: %v\n", serr)
			} else {
				fmt.Printf("       [learn] recorded %d new clue→answer entries to %s\n", added, dictPath)
			}
		}
	}

	// Best-effort auto-attach of the result screenshot (full page is acceptable start;
	// tight crop to just the grid like the 05-31 manual example in .klublotto/ is ideal
	// for the UI detail view but not required here). Only if the ledger row already
	// exists in Postgres (e.g. from prior wiki import or web UI run that did import).
	// NOTE: when run via web UI job, the CLI attach here runs *before* the post-job
	// ImportWikiDaily (which creates the row from the upsert md); thus first-of-day
	// UI-triggered krydsord may not attach on that run (row appears after). Subsequent
	// runs or direct CLI with pre-existing row (or manual ledger import) will attach.
	// This is acceptable for smallest change + matches original upsert+attach pattern.
	if dsn := os.Getenv("DATABASE_URL"); dsn != "" {
		if st, stErr := store.New(ctx, dsn); stErr == nil {
			defer st.Close()
			loc, locErr := time.LoadLocation("Europe/Copenhagen")
			if locErr != nil {
				loc = time.Local
			}
			dt := time.Now().In(loc).Format("2006-01-02")
			var id int64
			_ = st.Pool.QueryRow(ctx, `SELECT id FROM daily_ledger WHERE date = $1 AND game_slug = $2`, dt, "krydsord").Scan(&id)
			if id != 0 {
				if img, rdErr := os.ReadFile(shot); rdErr == nil && len(img) > 0 {
					_ = st.SetResultImage(ctx, id, img)
					fmt.Println("       attached result screenshot to Postgres daily_ledger.result_image")
				}
			}
		}
	}

	krydsordModel := wordModelLabel(cfg, *providerFlag)
	if vp, verr := krydsordVisionProvider(cfg); verr == nil {
		if n, ok := vp.(interface{ Name() string }); ok {
			if vn := strings.TrimSpace(n.Name()); vn != "" {
				krydsordModel = krydsordModel + " (vision: " + vn + ")"
			}
		}
	}
	notes := appendModelNote("Solved via clues OCR + LLM candidates + consistent grid. Saved via vendor API + Tjek løsning.", krydsordModel)
	notes = appendKrydsordBoardLink(notes, art.ImagePath)
	return upsertDailyGame(ctx, cfg, "Krydsord", "Danish clues-in-squares crossword", krydsordAnswerBoard(solvedGrid), true, true, notes)
}

// krydsordDeconstructPrompt asks a vision model to read a Scandinavian
// clue-square crossword and emit the full clue graph (clue text/image, direction,
// start coordinate, answer length) as JSON — WITHOUT solving. Stage 1 of the
// two-stage solver: get a correct structural graph first, solve later.
const krydsordDeconstructPrompt = `Do NOT solve anything yet.

This is a Scandinavian clue-square crossword.

Rules:
- Text in the left border gives horizontal clues.
- Text in the top border gives vertical clues.
- In split clue cells:
  - upper clue = horizontal answer
  - lower clue = vertical answer
- Images follow the same rules:
  - image in left border = horizontal clue
  - image in top border = vertical clue
  - image in a clue cell behaves exactly like text clues
- The top-left logo is NOT a clue.

First create a complete list of all clues.

For every clue report:
- clue text (or a short image description, prefixed "IMG: ")
- direction (Across = horizontal, Down = vertical)
- starting coordinate of the FIRST answer cell as {"row": R, "column": C} (1-indexed, row 1 = top, column 1 = left)
- answer length = the number of consecutive EMPTY WHITE cells the answer fills,
  counted starting at the cell IMMEDIATELY to the RIGHT of the clue cell (Across)
  or IMMEDIATELY BELOW the clue cell (Down). DO NOT count the clue cell itself.
  Stop counting at the next clue cell, image cell, or the edge of the grid.
  Count CELLS on the board — NOT the number of letters in the clue word.
  (Example: if there are 3 empty white cells to the right of "SKIBSDEL", the
  length is 3 — not 8 from the clue text, and not 4 by including the clue cell.)

Do not attempt solving.

Return ONLY a JSON object, no prose, in exactly this shape:
{
  "Across": [ {"clue": "REDSKAB", "direction": "Across", "start": {"row": 2, "column": 2}, "length": 9} ],
  "Down":   [ {"clue": "FARTØJ",  "direction": "Down",   "start": {"row": 2, "column": 2}, "length": 10} ]
}`

// krydsordVisionProvider picks the vision model for the krydsord graph AND
// clue-extraction steps. Override the default with OPENROUTER_VISION_MODEL
// (e.g. OPENROUTER_VISION_MODEL=~google/gemini-pro-latest or openai/gpt-5.4).
// The caller logs the chosen model.
func krydsordVisionProvider(cfg *config.Config) (llm.VisionProvider, error) {
	// An explicit vision model (VISION_MODEL / OPENROUTER_VISION_MODEL) is routed by
	// its slug syntax: "gemini[:model]" → native Gemini, "anthropic[:model]" → native
	// Anthropic, and an "author/model" slug → OpenRouter. This is what lets
	// VISION_MODEL=gemini:gemini-pro-latest hit Google directly instead of being
	// shoved into OpenRouter as an invalid model id.
	if m := strings.TrimSpace(cfg.OpenRouterVisionModel); m != "" {
		vp, err := llm.ResolveVision(m, providerKeys(cfg))
		if err != nil {
			return nil, err
		}
		// Clue OCR is transcription, not reasoning. Unbounded, gpt-5.5 spent
		// ~5,200 hidden reasoning tokens against ~700 tokens of clue output
		// (2026-07-17: 88% of the vision bill was thinking). Bound effort and
		// cap the completion so the credits-affordability gate can't trip on
		// the model's own huge default output ceiling.
		if orv, ok := vp.(*llm.OpenRouterVision); ok {
			if orv.ReasoningEffort == "" {
				orv.ReasoningEffort = "low"
			}
			if orv.MaxTokens == 0 {
				orv.MaxTokens = 16000
			}
		}
		return vp, nil
	}
	switch {
	case cfg.GeminiKey != "":
		return llm.NewGemini(cfg.GeminiKey, "gemini-2.5-pro"), nil
	case cfg.AnthropicKey != "":
		// Haiku for vision/OCR (fast, cheap, sufficient for reading clue text).
		return llm.NewAnthropic(cfg.AnthropicKey, "claude-haiku-4-5-20251001"), nil
	}
	return nil, fmt.Errorf("need OPENROUTER_API_KEY+OPENROUTER_VISION_MODEL, GEMINI_API_KEY, or ANTHROPIC_API_KEY")
}

// krydsordGraphJSON runs the stage-1 vision deconstruction: screenshot the
// crossword on the danskespil.dk parent page and return the clue-graph JSON
// (cleaned to the {…} object) plus the board image bytes (for a verify pass).
// Stays on the parent page — no iframe API call.
func krydsordGraphJSON(ctx context.Context, cfg *config.Config, br *browser.Client) (string, []byte, error) {
	ac, err := krydsordVisionProvider(cfg)
	if err != nil {
		return "", nil, err
	}
	if n, ok := ac.(interface{ Name() string }); ok {
		fmt.Printf("   [graph] vision model: %s\n", n.Name())
	}
	// Give the embedded board a moment to finish rendering, then screenshot —
	// CROPPED to the game iframe: the board is all the model needs, and the
	// parent-page chrome would only add image tokens (falls back to the full
	// page when the rect can't be found). No iframe navigation.
	br.WaitSettled(ctx)
	time.Sleep(1500 * time.Millisecond)
	stamp := time.Now().UTC().Format("20060102-150405")
	inputPath := filepath.Join(cfg.DataDir, "krydsord-graph-input-"+stamp+".png")
	imgBytes, err := klublotto.CropToGameIframe(ctx, br, "iframe[src*='krydsord']")
	if err != nil {
		return "", nil, fmt.Errorf("screenshot parent board: %w", err)
	}
	if len(imgBytes) == 0 {
		return "", nil, fmt.Errorf("parent screenshot was empty")
	}
	_ = os.WriteFile(inputPath, imgBytes, 0o644)
	fmt.Printf("   [graph] input image: %s\n", inputPath)
	visionCtx, cancel := context.WithTimeout(ctx, 300*time.Second)
	raw, err := ac.ExtractFromImage(visionCtx, imgBytes, "image/png", krydsordDeconstructPrompt)
	cancel()
	if err != nil {
		return "", nil, fmt.Errorf("vision call failed: %w", err)
	}
	_ = os.WriteFile(filepath.Join(cfg.DataDir, "krydsord-graph-raw.txt"), []byte(raw), 0o644)
	return klublotto.ExtractJSONObject(strings.TrimSpace(raw)), imgBytes, nil
}

// krydsordVerifyPrompt asks the model to re-check a graph against the image,
// focusing on the two things vision gets wrong most: answer length and direction.
const krydsordVerifyPrompt = `Du har tidligere lavet nedenstående clue-graph for det vedhæftede skandinaviske clue-square krydsord. VERIFICÉR den mod billedet og RET fejl.

Fokusér især på (det er her fejlene plejer at være):
1. LÆNGDE = antal sammenhængende TOMME HVIDE felter svaret fylder, talt FRA feltet lige til HØJRE for ledetråds-feltet (Across) eller lige UNDER ledetråds-feltet (Down).
   - Medregn ALDRIG selve ledetråds-feltet (det med teksten/billedet).
   - Stop ved næste ledetråds-felt, billed-felt eller brættets kant.
   - Tæl FELTER på billedet — IKKE bogstaver i ledetråds-ordet.
   - Gå hver post igennem og TÆL felterne på billedet igen.
   - Eksempel: er der 3 tomme hvide felter til højre for "SKIBSDEL", så er length = 3 (ikke 8 fra teksten, ikke 4 ved at tælle ledetråds-feltet med). "SMALL" med 1 tomt felt til højre = length 1.
2. RETNING: Across = vandret (svaret fylder felter til HØJRE for ledetråden), Down = lodret (svaret fylder felter NEDAD under ledetråden). Ledetråd i topkanten = Down. Ledetråd i venstrekant = Across. I et delt ledetråds-felt: øverste tekst = Across, nederste tekst = Down.

Bevar ledetråds-teksterne og startkoordinaterne. Ret kun length/direction (og flyt en post mellem Across/Down hvis retningen var forkert).

Returner KUN det rettede JSON i NØJAGTIG samme format: Across/Down lister med "clue", "direction", "start" som {"row": R, "column": C}, og "length". Ingen anden tekst.

Graph der skal verificeres:
`

// verifyKrydsordGraph sends the board image + a produced graph back to the vision
// model and asks it to correct lengths/directions. Returns the corrected graph
// JSON, or an error (callers fall back to the unverified graph).
func verifyKrydsordGraph(ctx context.Context, cfg *config.Config, imgBytes []byte, graphJSON string) (string, error) {
	ac, err := krydsordVisionProvider(cfg)
	if err != nil {
		return "", err
	}
	visionCtx, cancel := context.WithTimeout(ctx, 300*time.Second)
	raw, err := ac.ExtractFromImage(visionCtx, imgBytes, "image/png", krydsordVerifyPrompt+graphJSON)
	cancel()
	if err != nil {
		return "", err
	}
	_ = os.WriteFile(filepath.Join(cfg.DataDir, "krydsord-graph-verify-raw.txt"), []byte(raw), 0o644)
	out := klublotto.ExtractJSONObject(strings.TrimSpace(raw))
	if !strings.Contains(out, "Across") && !strings.Contains(out, "Down") {
		return "", fmt.Errorf("verify response had no usable graph")
	}
	return out, nil
}

// deconstructKrydsord runs stage 1 only: produce + (optionally) verify + print +
// save the clue graph.
func deconstructKrydsord(ctx context.Context, cfg *config.Config, br *browser.Client, verify bool) error {
	fmt.Printf("[graph] deconstructing crossword into a clue graph (no solving)...\n")
	graph, imgBytes, err := krydsordGraphJSON(ctx, cfg, br)
	if err != nil {
		return fmt.Errorf("krydsord --graph: %w", err)
	}
	if verify {
		fmt.Println("[graph] verifying graph against the image (length + direction)...")
		if corrected, verr := verifyKrydsordGraph(ctx, cfg, imgBytes, graph); verr != nil {
			fmt.Printf("   [graph] verify pass failed (%v) — keeping the initial graph\n", verr)
		} else {
			graph = corrected
			fmt.Println("   [graph] applied verified/corrected graph")
		}
	}
	out := graph
	var pretty bytes.Buffer
	if json.Indent(&pretty, []byte(graph), "", "  ") == nil {
		out = pretty.String()
	}
	graphPath := filepath.Join(cfg.DataDir, "krydsord-graph-"+time.Now().UTC().Format("20060102-150405")+".json")
	_ = os.WriteFile(graphPath, []byte(out+"\n"), 0o644)
	fmt.Println("\n== Clue graph (stage 1) ==")
	fmt.Println(out)
	fmt.Printf("\nSaved: %s\n", graphPath)
	return nil
}

// latestKrydsordGraph returns the most recently saved stage-1 clue graph in dir
// (krydsord-graph-*.json, written by `make krydsord-graph`), or an error telling
// the user to produce one first.
func latestKrydsordGraph(dir string) (string, error) {
	matches, _ := filepath.Glob(filepath.Join(dir, "krydsord-graph-*.json"))
	var newest string
	var newestT time.Time
	for _, m := range matches {
		fi, err := os.Stat(m)
		if err != nil {
			continue
		}
		if fi.ModTime().After(newestT) {
			newestT, newest = fi.ModTime(), m
		}
	}
	if newest == "" {
		return "", fmt.Errorf("no saved clue graph in %s — run `make krydsord-graph` first, verify the printed graph is correct, then run `make krydsord-solve` (or pass GRAPH_FILE=path to a known-good graph)", dir)
	}
	return newest, nil
}

// solveKrydsord runs stage 2 from a PREVIOUSLY-VALIDATED clue graph. Vision
// deconstruction (stage 1) is non-deterministic, so we never re-roll it here:
// solve loads the graph from --graph-file, or the most recent one saved by
// `make krydsord-graph`, builds the CSP deterministically (no AI), and asks the
// reasoning model to fill it in. Prints the answers + a CSP validation report;
// does not submit.
func solveKrydsord(ctx context.Context, cfg *config.Config, br *browser.Client, graphFile, solutionFile, provider string, learn, dry, submit bool) error {
	if strings.TrimSpace(graphFile) == "" {
		latest, err := latestKrydsordGraph(cfg.DataDir)
		if err != nil {
			return fmt.Errorf("krydsord --solve: %w", err)
		}
		graphFile = latest
	}
	b, err := os.ReadFile(graphFile)
	if err != nil {
		return fmt.Errorf("read graph %s: %w", graphFile, err)
	}
	graphJSON := klublotto.ExtractJSONObject(string(b))
	fmt.Printf("[solve] using validated graph: %s\n", graphFile)

	var g klublotto.KrydsordGraph
	if err := json.Unmarshal([]byte(graphJSON), &g); err != nil {
		return fmt.Errorf("krydsord --solve: parse graph JSON: %w", err)
	}
	if len(g.Across)+len(g.Down) == 0 {
		return fmt.Errorf("krydsord --solve: graph has no clues")
	}
	csp := klublotto.BuildKrydsordCSP(g)
	cspJSON, _ := json.MarshalIndent(csp, "", "  ")
	_ = os.WriteFile(filepath.Join(cfg.DataDir, "krydsord-csp.json"), append(cspJSON, '\n'), 0o644)
	board := klublotto.RenderKrydsordBoard(csp)
	_ = os.WriteFile(filepath.Join(cfg.DataDir, "krydsord-board.txt"), []byte(board), 0o644)
	fmt.Printf("[solve] %d across, %d down, %d crossings (CSP)\n", len(g.Across), len(g.Down), csp.CrossingCount())
	fmt.Println("\n== Board ==")
	fmt.Println(board)

	// Our own learned clue dictionary: feed any entries whose clue is in today's
	// puzzle into the prompt as preferred answers.
	dictPath := filepath.Join(wikiRoot(), "concepts", "krydsord-clues.json")
	dict := klublotto.LoadKrydsordDict(dictPath)
	var clueTexts []string
	for _, c := range g.Across {
		clueTexts = append(clueTexts, c.Clue)
	}
	for _, c := range g.Down {
		clueTexts = append(clueTexts, c.Clue)
	}
	dictLines := dict.MatchingLines(clueTexts)
	if len(dictLines) > 0 {
		fmt.Printf("[solve] %d clue(s) matched the learned dictionary\n", len(dictLines))
	}

	// Obtain the solution JSON: either from a saved --solution-file (skip the LLM,
	// e.g. to re-submit a solve you already trust) or by prompting the model.
	var clean, solveSource string
	if strings.TrimSpace(solutionFile) != "" {
		b, rerr := os.ReadFile(solutionFile)
		if rerr != nil {
			return fmt.Errorf("krydsord --solve: read --solution-file %s: %w", solutionFile, rerr)
		}
		clean = klublotto.ExtractJSONObject(strings.TrimSpace(string(b)))
		solveSource = "saved solution " + filepath.Base(solutionFile)
		fmt.Printf("[solve] using saved solution: %s (skipping the LLM)\n", solutionFile)
	} else {
		// The board + CSP + prompt are built deterministically (no AI) — do that
		// first so --dry-run can inspect them without an LLM key/call.
		prompt := buildKrydsordSolvePrompt(string(cspJSON), board, dictLines)
		promptPath := filepath.Join(cfg.DataDir, "krydsord-solve-prompt.txt")
		_ = os.WriteFile(promptPath, []byte(prompt), 0o644)
		fmt.Printf("   [solve] board (CSP): %s\n   [solve] prompt:      %s\n", filepath.Join(cfg.DataDir, "krydsord-csp.json"), promptPath)
		if dry {
			fmt.Printf("\n[solve] --dry-run: generated board + CSP prompt, not calling the LLM.\nPrompt saved: %s\n", promptPath)
			return nil
		}
		p, perr := wordProvider(cfg, provider)
		if perr != nil {
			return perr
		}
		// Full-grid answer (~44 slots as JSON) needs more room than the shared
		// candidate-list default.
		if or, ok := p.(*llm.OpenRouter); ok {
			or.MaxTokens = defaultOpenRouterMaxTokensGrid
			or.ReasoningEffort = krydsordGridReasoningEffort
		}
		solveSource = p.Name()
		fmt.Printf("   [solve] model: %s\n", p.Name())
		// Retry: the empty-content failure mode is intermittent.
		var raw string
		for attempt := 1; attempt <= 3; attempt++ {
			solveCtx, cancel := context.WithTimeout(ctx, 540*time.Second)
			r, callErr := p.GenerateJSON(solveCtx, prompt, 0.2)
			cancel()
			if callErr != nil {
				return fmt.Errorf("krydsord --solve: provider failed: %w", callErr)
			}
			raw = r
			if strings.Contains(r, "{") && strings.Contains(r, "}") {
				break
			}
			fmt.Printf("   [solve] attempt %d returned no JSON (reasoning model emptied its output) — retrying...\n", attempt)
		}
		_ = os.WriteFile(filepath.Join(cfg.DataDir, "krydsord-solve-raw.txt"), []byte(raw), 0o644)
		if !strings.Contains(raw, "{") {
			return fmt.Errorf("krydsord --solve: model returned no JSON after 3 attempts (saved krydsord-solve-raw.txt) — try --provider openai/gpt-5.5 or another non-reasoning model")
		}
		clean = klublotto.ExtractJSONObject(strings.TrimSpace(raw))
	}
	out := clean
	var pretty bytes.Buffer
	if json.Indent(&pretty, []byte(clean), "", "  ") == nil {
		out = pretty.String()
	}
	stamp := time.Now().UTC().Format("20060102-150405")
	solPath := filepath.Join(cfg.DataDir, "krydsord-solution-"+stamp+".json")
	_ = os.WriteFile(solPath, []byte(out+"\n"), 0o644)
	fmt.Println("\n== Solution (stage 2) ==")
	fmt.Println(out)
	fmt.Printf("\nSaved: %s\n", solPath)

	// Parse the answers tolerantly: reasoning models often truncate the JSON
	// array, which a strict Unmarshal rejects wholesale. Salvage every complete
	// {…} object so we still get the answers that did come through.
	answers := klublotto.ParseKrydsordAnswers(clean)
	answersByID := map[string]string{}
	for _, a := range answers {
		if a.ID != "" {
			answersByID[a.ID] = klublotto.NormalizeDanishLetters(a.Answer)
		}
	}
	if n := len(answersByID); n < len(csp.Entries) {
		fmt.Printf("\n[solve] parsed %d of %d answers — the response was likely truncated (reasoning models do this).\n           Try a non-reasoning model: make krydsord-solve SOLVE_MODEL=openai/gpt-5.4 GRAPH_FILE=...\n", n, len(csp.Entries))
	}

	// Validate against the CSP: lengths, missing entries, and crossing conflicts.
	// This surfaces exactly the kind of errors the model makes (wrong-length
	// answers, dropped entries, letters that disagree at a shared cell).
	issues := klublotto.ValidateKrydsordSolution(csp, answersByID)
	fmt.Println("\n== Validering (mod CSP) ==")
	if len(issues) == 0 {
		fmt.Printf("Alle %d poster besvaret, længder og krydsninger passer ✓\n", len(csp.Entries))
	} else {
		fmt.Printf("%d problem(er) — løsningen er ikke konsistent endnu:\n", len(issues))
		for _, is := range issues {
			fmt.Println("-", is)
		}
		fmt.Println("(disse fejl er typisk forkert længde, manglende poster, eller krydsende bogstaver der ikke stemmer)")
	}

	// --learn: merge this run's clue→answer pairs into the learned dictionary.
	// Opt-in (the answers are not yet board-verified), so the user only commits a
	// solve they trust. Verified auto-learning will come with stage 3 (submit).
	if learn {
		added := 0
		for _, a := range answers {
			if dict.Add(a.Clue, a.Answer) {
				added++
			}
		}
		if err := dict.Save(dictPath); err != nil {
			fmt.Printf("   [learn] failed to save dictionary: %v\n", err)
		} else {
			fmt.Printf("   [learn] added %d new clue→answer entries to %s\n", added, dictPath)
		}
	}

	// Stage 3: fill the board on danskespil.dk and submit. Only when the solution
	// is fully consistent against the CSP — we never submit a grid with wrong
	// lengths, missing entries, or crossing conflicts.
	if submit {
		if len(issues) > 0 {
			return fmt.Errorf("krydsord --solve --submit: solution not consistent (%d issue(s)) — not submitting; re-solve until validation is clean", len(issues))
		}
		fmt.Println("\n[submit] solution is consistent — opening danskespil.dk and filling the board...")
		openCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		err := openGameWithLogin(openCtx, br, cfg, klublotto.OpenKrydsord)
		cancel()
		if err != nil {
			return fmt.Errorf("submit: open krydsord: %w", err)
		}
		extractCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		data, derr := klublotto.ExtractKrydsordData(extractCtx, br)
		cancel()
		if derr != nil {
			return fmt.Errorf("submit: extract krydsord API data: %w", derr)
		}
		grid := klublotto.BuildKrydsordGridFromAnswers(csp, answersByID, data.CellCountX, data.CellCountY)
		// Safety net: the built grid must match the live mask exactly. If the graph
		// coordinates didn't line up with the API grid, this fails and we DON'T submit.
		if chk := klublotto.ValidateKrydsordAnswerGrid(data, grid); !chk.OK {
			for _, e := range chk.Errors {
				fmt.Println("   [submit] grid mismatch:", e)
			}
			return fmt.Errorf("submit: built grid does not match the live mask (%d errors) — not submitting", len(chk.Errors))
		} else {
			fmt.Printf("   [submit] grid validates against the live mask (%d answer cells) — submitting...\n", chk.AnswerN)
		}
		submitCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		serr := submitKrydsord(submitCtx, br, cfg.DataDir, data, grid)
		cancel()
		shot := filepath.Join(cfg.DataDir, "krydsord-result-"+time.Now().UTC().Format("20060102-150405")+".png")
		_ = br.Screenshot(ctx, shot)
		if serr != nil {
			if errors.Is(serr, errKrydsordNotSolved) {
				return recordKrydsordFailure(ctx, cfg, grid, "", wordModelLabel(cfg, provider), "Tofaset graph→CSP→LLM ("+solveSource+").")
			}
			return fmt.Errorf("submit: %w", serr)
		}
		fmt.Println("\n🎉 Krydsord submitted and confirmed correct!")
		// Verified learning: the solution is confirmed, so record every clue→answer.
		added := 0
		for _, a := range answers {
			if dict.Add(a.Clue, a.Answer) {
				added++
			}
		}
		if err := dict.Save(dictPath); err == nil && added > 0 {
			fmt.Printf("   [learn] recorded %d verified clue→answer entries to %s\n", added, dictPath)
		}
		return upsertDailyGame(ctx, cfg, "Krydsord", "Danish clues-in-squares crossword", krydsordAnswerBoard(grid), true, true,
			fmt.Sprintf("Solved via two-stage graph→CSP→LLM (%s).", solveSource))
	}
	return nil
}

// krydsordClueHints lists common Scandinavian-crossword conventions the solver
// should consider. These are recurring "tricks" (Roman numerals for numbers,
// record formats, solfège notes, short function words, chemical symbols, …) that
// a general model often misses on Danish boards. Extend this list as we learn
// more board-specific conventions.
const krydsordClueHints = `TYPISKE KRYDSORD-TRICKS (skandinavisk krydsord — brug hvor det passer med længde og krydsninger):
- Tal skrives ofte som ROMERTAL: I=1, V=5, X=10, L=50, C=100, D=500, M=1000. Fx "1500"=MD, "1100"=MC, "2000"=MM, "51"=LI, "9"=IX, "4"=IV.
- "PLADE"/grammofonplade-format: LP, EP (evt. CD, SINGLE).
- Solmisation → node: DO=C, RE=D, MI=E, FA=F, SOL/SO=G, LA=A, TI=B (på dansk H). Fx ledetråd "MI" → E.
- Sportsstævne/mesterskab: VM (verdensmesterskab), OL (olympiske lege), DM (danmarksmesterskab), NM (nordisk mesterskab), EM (europamesterskab).
- "I DAG"/"IDAG" → DD (dags dato).
- Verdenshjørne/retning: N, S, Ø, V (nord/syd/øst/vest), samt NØ, NV, SØ, SV.
- Personligt stedord: JEG, DU, HAN, HUN, DEN, DET, VI, I, DE, MIG, DIG, SIG, OS, JER, DEM.
- Forholdsord: PÅ, I, AF, TIL, VED, OM, FOR, MED, UD, OP, AD.
- Bindeord: OG, MEN, ELLER, FOR, SÅ, AT.
- Kemisk tegn: ILT=O, BRINT=H, KULSTOF=C, JERN=FE, GULD=AU, SØLV=AG, KOBBER=CU, NATRIUM=NA.
- Udråb: AH, OH, AV, HØ, FY, NÅ, ØV.
- Et LAND som ledetråd → landekode (2 bogstaver, ISO): TYRKIET=TR, DANMARK=DK, NORGE=NO, SVERIGE=SE, TYSKLAND=DE, ITALIEN=IT, SPANIEN=ES, FRANKRIG=FR, USA=US, ØSTRIG=AT, SCHWEIZ=CH, POLEN=PL.
- Engelske ledetråde kan forekomme (fx SMALL, LARGE); oversæt til det danske svar (SMALL→LILLE/S, LARGE→STOR/L) medmindre svaret tydeligvis er en forkortelse.

KRITISK — KUN RIGTIGE DANSKE ORD:
- Svaret er ALTID dansk. Brug ALDRIG svenske/norske/engelske former (fx lyn = "LYN" på dansk, IKKE det svenske "ELD").
- Opfind ALDRIG ord for at få længden til at passe (fx "TRAWLERSL" er ikke et ord).
- Forkort ALDRIG et rigtigt ord til en ikke-eksisterende form (fx "MANEGE" må ikke afkortes til "MANEG"). Vælg et andet ord der har den rigtige længde OG findes i Den Danske Ordbog.`

// buildKrydsordSolvePrompt assembles the stage-2 solving prompt: convention
// hints, learned-dictionary answers, and the flattened CSP structure (entries +
// shared cells). The CSP gives the model exact geometry and crossings so it can
// focus purely on language — framed as a Danish crossword using Den Danske Ordbog.
func buildKrydsordSolvePrompt(cspJSON, board string, dictLines []string) string {
	var b strings.Builder
	b.WriteString("Du løser et DANSK skandinavisk krydsord (clue-square crossword).\n")
	b.WriteString("Alle svar er danske ord/udtryk og SKAL findes i Den Danske Ordbog (ordnet.dk/ddo). Ingen svenske/norske/engelske former.\n\n")
	b.WriteString(krydsordClueHints + "\n\n")
	if strings.TrimSpace(board) != "" {
		b.WriteString("BRÆT-LAYOUT (· = svar-felt i én post, + = krydsning mellem en vandret og en lodret post, blank = ikke et svar-felt). Række/kolonne-tal matcher celle-id'erne \"r<række>c<kolonne>\":\n")
		b.WriteString(board)
		b.WriteString("\n")
	}
	if len(dictLines) > 0 {
		b.WriteString("KENDTE SVAR FRA EGEN ORDBOG (set i tidligere krydsord — foretræk disse hvis længde + krydsninger passer):\n")
		for _, l := range dictLines {
			b.WriteString("- " + l + "\n")
		}
		b.WriteString("\n")
	}

	b.WriteString(`Krydsordet er fladet ud som en CSP-struktur (JSON nedenfor):
- "entries": hver post (A* = vandret, D* = lodret) har "clue", "length" og "cells" — de celler posten fylder i rækkefølge. Celle nr. k i listen svarer til bogstav nr. k i svaret.
- "cells": for hver celle, listen af "POST:position" der deler cellen. Når en celle deles af flere poster, SKAL bogstavet være IDENTISK på de positioner (det er en krydsning).

CSP:
`)
	b.WriteString(cspJSON)
	b.WriteString(`

Fremgangsmåde (følg denne rækkefølge):
1. Løs FØRST de sikre, korte poster: tal→romertal (1500=MD), noder (MI=E), billeder (IMG: is-vaffel→IS), forkortelser, stedord/forholdsord. Disse er ankre.
2. Skriv ankrenes bogstaver ind i deres celler. Brug "cells"-kortet til at se, hvilke bogstaver de dermed LÅSER i de krydsende poster.
3. Løs de lange poster, så de matcher de allerede låste bogstaver (fx mønster "_ _ _ M E _ _ I _"). FORKAST et gæt der ikke passer mønsteret — også selvom ordet ellers passer ledetråden godt.
4. Gentag indtil alle poster er udfyldt og alle krydsninger stemmer.

KRAV (overhold dem nøje):
- Besvar HVER eneste post i "entries" — både alle A* (vandrette) og alle D* (lodrette). Udelad ingen.
- Tæl bogstaverne: hvert svar SKAL have præcis "length" bogstaver, hverken flere eller færre.
- Alle delte celler SKAL ende med samme bogstav i de poster der krydser der.

Returner KUN JSON i dette format (ingen anden tekst):
{"answers":[{"id":"A1","clue":"...","answer":"SVAR","confidence":"high|medium|low"}]}
- "answer" skal være med STORE bogstaver, kun danske bogstaver (A-Z, Æ, Ø, Å), og have præcis "length" bogstaver.
`)
	return b.String()
}

// krydsordAnswerCellIndex returns the 0-based DOM-order index of the answer
// cell at (targetRow, targetCol) — both 0-indexed — within the solved grid.
// Answer cells are positions where the character is an uppercase Danish letter.
// The DOM order of cells in the snapshot matches row-major iteration of answer
// cells in solvedGrid. Returns -1 if not found.
func krydsordAnswerCellIndex(solvedGrid []string, targetRow, targetCol int) int {
	idx := 0
	for r, rowStr := range solvedGrid {
		for c, ch := range []rune(rowStr) {
			if isKrydsordAnswerLetter(ch) {
				if r == targetRow && c == targetCol {
					return idx
				}
				idx++
			}
		}
	}
	return -1
}

func isKrydsordAnswerLetter(ch rune) bool {
	return (ch >= 'A' && ch <= 'Z') || ch == 'Æ' || ch == 'Ø' || ch == 'Å'
}

func countKrydsordSlots(slots []klublotto.KrydsordSlot, direction string) int {
	n := 0
	for _, slot := range slots {
		if slot.Direction == direction {
			n++
		}
	}
	return n
}

// enterKrydsordGameFrame switches the browser into the krydsord game iframe
// (a cross-origin OOPIF) and confirms the board has actually rendered inside it.
// Two things race: the board iframe attaches lazily after the parent loads, and
// the OOPIF CDP session attaches slightly after br.Frame() returns — so we
// re-enter and re-check until the `.cell` divs appear (a frame switch that
// "succeeds" but lands on the main session evaluates against the parent doc,
// which has no .cell). On success the caller must switch back with br.Frame("").
func enterKrydsordGameFrame(ctx context.Context, br *browser.Client) error {
	selectors := []string{
		klublotto.GameIframe,
		"iframe[src*='krydsord']",
		"iframe[src*='kryds']",
	}
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		for _, sel := range selectors {
			if br.Frame(ctx, sel) == nil {
				// Verify we're inside the game frame and the grid has rendered.
				n, _ := br.Eval(ctx, `String(document.querySelectorAll('.cell').length)`)
				if cnt, _ := strconv.Atoi(strings.TrimSpace(n)); cnt > 0 {
					return nil
				}
			}
		}
		time.Sleep(800 * time.Millisecond)
	}
	return fmt.Errorf("krydsord board cells never rendered inside the game iframe")
}

// errKrydsordNotSolved is returned by submitKrydsord when the grid was filled and
// submitted but Danske Spil rejected it ("Opgaven er ikke løst korrekt") — i.e. a
// genuine wrong-solution failure, as opposed to a technical/timeout error. Callers
// use errors.Is to record a not-solved ledger row and exit cleanly instead of
// hard-failing.
var errKrydsordNotSolved = errors.New("krydsord submitted but not solved correctly")

// recordKrydsordFailure logs a not-solved Krydsord attempt to the daily ledger
// (registered=no) and prints a clear failure line. The Danish failure screen
// reveals no correct solution, so we record the grid we submitted plus a loss tag.
func recordKrydsordFailure(ctx context.Context, cfg *config.Config, grid []string, imagePath, model, source string) error {
	fmt.Println("\n❌ Krydsord not solved — Danske Spil rejected the submitted grid (ikke løst korrekt).")
	note := "Ikke løst — indsendt gitter blev afvist (ikke løst korrekt)."
	if strings.TrimSpace(source) != "" {
		note += " " + source
	}
	note = appendModelNote(note, model)
	note = appendKrydsordBoardLink(note, imagePath)
	return upsertDailyGame(ctx, cfg, "Krydsord", "Danish clues-in-squares crossword", krydsordAnswerBoard(grid), true, false, note)
}

// krydsordBoardsDir is the TRACKED (non-gitignored) home for archived board
// images — .klublotto/ itself is gitignored, so a link there would 404 on
// GitHub. One copy per calendar day (Europe/Copenhagen, matching the daily
// ledger's date key); same-day reruns overwrite it, which is fine since the
// board is identical across retries of the same daily puzzle.
func krydsordBoardsDir() string {
	return filepath.Join(wikiRoot(), "sources", "krydsord-boards")
}

// appendKrydsordBoardLink copies the board JPEG (read from the local,
// gitignored .klublotto/ path) into the tracked wiki/sources/krydsord-boards/
// directory and appends a markdown link to notes, so the daily ledger carries
// a real, committed reference to what the puzzle looked like — not just a
// local path that goes dead once .klublotto/ is cleaned or the machine
// changes. Best-effort: a copy failure is logged but never blocks recording
// the day's result.
func appendKrydsordBoardLink(notes, imagePath string) string {
	if strings.TrimSpace(imagePath) == "" {
		return notes
	}
	img, err := os.ReadFile(imagePath)
	if err != nil || len(img) == 0 {
		fmt.Printf("       [board-archive] could not read %s: %v\n", imagePath, err)
		return notes
	}
	loc, err := time.LoadLocation("Europe/Copenhagen")
	if err != nil {
		loc = time.Local
	}
	date := time.Now().In(loc).Format("2006-01-02")
	dir := krydsordBoardsDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fmt.Printf("       [board-archive] mkdir %s: %v\n", dir, err)
		return notes
	}
	dst := filepath.Join(dir, "krydsord-board-"+date+".jpg")
	if err := os.WriteFile(dst, img, 0o644); err != nil {
		fmt.Printf("       [board-archive] write %s: %v\n", dst, err)
		return notes
	}
	fmt.Println("       board image archived:", dst)
	link := fmt.Sprintf("[Board image](%skrydsord-boards/krydsord-board-%s.jpg)", dailySourcesRel, date)
	if strings.TrimSpace(notes) == "" {
		return link
	}
	return strings.TrimRight(notes, " ") + " " + link
}

func submitKrydsord(ctx context.Context, br *browser.Client, dataDir string, data klublotto.KrydsordData, solvedGrid []string) error {
	if len(solvedGrid) == 0 {
		return fmt.Errorf("no solved grid to submit")
	}
	// Letters of the solved grid in row-major order. The board's .cell divs, sorted
	// by their (top,left) pixel position, come out in the same row-major order, so
	// the i-th cell gets the i-th letter.
	var letters []string
	for _, rowstr := range solvedGrid {
		for _, ch := range []rune(rowstr) {
			if isKrydsordAnswerLetter(ch) {
				letters = append(letters, string(ch))
			}
		}
	}

	reused, err := fillAndCheckKrydsord(ctx, br, dataDir, letters, true)
	// The board we reuse has sat idle while the LLM solved. If it took the letters
	// but never answered Tjek løsning, try once more on a freshly loaded page
	// before calling the submit failed. A rejection is a real answer, not this.
	if reused && err != nil && !errors.Is(err, errKrydsordNotSolved) && ctx.Err() == nil {
		fmt.Printf("       the open board did not answer (%v) — reloading it and submitting again\n", err)
		_, err = fillAndCheckKrydsord(ctx, br, dataDir, letters, false)
	}
	return err
}

// krydsordGameFrameRectJS reads the game iframe's viewport rect from the parent
// page (a cross-origin iframe's rect is only visible from the parent), plus its
// src so a stray iframe from another game is not mistaken for the board.
const krydsordGameFrameRectJS = `JSON.stringify((()=>{const f=document.querySelector("iframe.kl-game__iframe");if(!f)return{x:-1,y:-1,w:0,h:0,src:""};const r=f.getBoundingClientRect();return{x:r.x,y:r.y,w:r.width,h:r.height,src:f.src||""};})())`

type krydsordFrameRect struct {
	X, Y, W, H float64
	Src        string
}

func readKrydsordFrameRect(ctx context.Context, br *browser.Client) (krydsordFrameRect, string, bool) {
	raw, _ := br.Eval(ctx, krydsordGameFrameRectJS)
	var r krydsordFrameRect
	ok := json.Unmarshal([]byte(raw), &r) == nil && r.X >= 0 && r.W > 0 && r.H > 0
	return r, raw, ok
}

// reuseKrydsordBoard checks whether the browser still shows the board the run
// opened at step 1, ready to type into: the Krydsord game iframe laid out on the
// parent page, its cells rendered, Tjek løsning on screen and no result overlay.
// On success the daemon is left inside the game frame. Extraction reads the API
// from inside the frame and goes back to the parent, so this is the normal case
// on a `make krydsord` run.
func reuseKrydsordBoard(ctx context.Context, br *browser.Client) (krydsordFrameRect, bool) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rect, _, ok := readKrydsordFrameRect(ctx, br)
	if !ok || !strings.Contains(strings.ToLower(rect.Src), "krydsord") {
		return rect, false
	}
	if br.Frame(ctx, klublotto.GameIframe) != nil {
		return rect, false
	}
	raw, _ := br.Eval(ctx, `JSON.stringify({cells:document.querySelectorAll('.cell').length,text:String(document.body?(document.body.innerText||''):'').toLowerCase()})`)
	var st struct {
		Cells int    `json:"cells"`
		Text  string `json:"text"`
	}
	live := json.Unmarshal([]byte(raw), &st) == nil && st.Cells > 0
	for _, m := range append(append([]string{}, krydsordSuccessMarkers...), krydsordFailureMarkers...) {
		if live && strings.Contains(st.Text, m) {
			live = false
		}
	}
	if live {
		_, _, live = krydsordButtonCenter(ctx, br, "tjek løsning", "tjek losning")
	}
	if !live {
		klublotto.LeaveFrame(br)
	}
	return rect, live
}

// fillAndCheckKrydsord types the letters into the board and clicks Tjek løsning.
// With allowReuse it fills the board already on screen when that board is live
// (reuseKrydsordBoard), and otherwise reloads the parent page first. It reports
// whether it reused the board.
func fillAndCheckKrydsord(ctx context.Context, br *browser.Client, dataDir string, letters []string, allowReuse bool) (reused bool, err error) {
	// A previous run that died inside the game frame can leave the daemon pointed
	// at a frame that no longer exists: eval then silently falls back to the main
	// page while snapshot fails or hangs on the dead frame id. Start from main.
	klublotto.LeaveFrame(br)
	boardStart := time.Now()

	// The board is a cross-origin OOPIF whose answer cells are bare clickable divs
	// with no accessibility role — they never appear in the snapshot (interactive
	// OR cursor), so there are no refs to click. But they DO take real input: a
	// genuine mouse click at the cell's screen position selects it, after which the
	// game's document-level keydown handler accepts the typed letter. So we fill by
	// coordinate, offset by the iframe's position on the parent.
	var ifr krydsordFrameRect
	if allowReuse {
		ifr, reused = reuseKrydsordBoard(ctx, br)
	}
	if reused {
		fmt.Println("       board still open — filling it without reloading the page")
	} else {
		// Open the Danske Spil *parent* so the game iframe is embedded; the parent
		// receives gameCompleted etc and awards the daily lod. We deliberately do NOT
		// navigate to the standalone iframe URL — that URL carries a single-use
		// launcher token and, loaded directly, hangs forever on the red loading
		// spinner.
		//
		// OpenSettled, not Open: a plain Open waits for danskespil's trackers to go
		// quiet, which held the run for ~30s between "Solved Grid" and the first
		// typed letter. The polls below wait for what the fill actually needs.
		fmt.Println("       opening parent page (iframe embedded for registration)...")
		if err := br.OpenSettled(ctx, klublotto.KrydsordURL); err != nil {
			return false, fmt.Errorf("open parent for krydsord submit: %w", err)
		}

		// On a slow danskespil day the iframe isn't attached/laid out within a fixed
		// delay — reading its rect then returned {x:-1} and aborted the submit. Poll
		// for a valid, laid-out rect (mirrors the extraction-side iframe readiness).
		rectDeadline := time.Now().Add(30 * time.Second)
		for {
			rect, raw, ok := readKrydsordFrameRect(ctx, br)
			if ok {
				ifr = rect
				break
			}
			if time.Now().After(rectDeadline) || ctx.Err() != nil {
				return false, fmt.Errorf("krydsord game iframe not found on parent page within budget (last raw=%s)", raw)
			}
			time.Sleep(800 * time.Millisecond)
		}

		// Switch into the OOPIF and confirm the grid rendered.
		if err := enterKrydsordGameFrame(ctx, br); err != nil {
			return false, fmt.Errorf("enter krydsord game iframe: %w", err)
		}
	}
	defer klublotto.LeaveFrame(br)
	fmt.Printf("       board ready in %.1fs\n", time.Since(boardStart).Seconds())

	// Collect every answer cell's center (frame-viewport coords), sorted row-major.
	cellsRaw, _ := br.Eval(ctx, `JSON.stringify((()=>{const cs=Array.from(document.querySelectorAll(".cell"));const p=cs.map(c=>{const r=c.getBoundingClientRect();return {x:r.x+r.width/2,y:r.y+r.height/2,t:parseFloat(c.style.top)||r.y,l:parseFloat(c.style.left)||r.x};});p.sort((a,b)=>Math.abs(a.t-b.t)>5?a.t-b.t:a.l-b.l);return p.map(o=>({x:Math.round(o.x),y:Math.round(o.y)}));})())`)
	var cells []struct {
		X int `json:"x"`
		Y int `json:"y"`
	}
	if err := json.Unmarshal([]byte(cellsRaw), &cells); err != nil {
		return reused, fmt.Errorf("read krydsord cell positions: %w (raw=%s)", err, cellsRaw)
	}
	if len(cells) != len(letters) {
		fmt.Printf("       [warn] cell count %d != answer letters %d — filling min(...)\n", len(cells), len(letters))
	}
	n := len(cells)
	if len(letters) < n {
		n = len(letters)
	}
	fmt.Printf("       filling %d answer cells by coordinate (iframe at %.0f,%.0f)...\n", n, ifr.X, ifr.Y)
	fillStart := time.Now()
	fillCell := func(i int, settle time.Duration) {
		absX := int(ifr.X) + cells[i].X
		absY := int(ifr.Y) + cells[i].Y
		if err := br.MouseClick(ctx, absX, absY); err != nil {
			return
		}
		time.Sleep(settle) // let the click select the cell
		// The game captures document-level keydowns, so Press works for every
		// letter — including Æ/Ø/Å.
		_ = br.Press(ctx, letters[i])
	}
	// Fill fast, then read the board back and redo only the cells that did not
	// take. The old fixed 110ms per cell (8s+ of pure sleep on a 74-cell grid)
	// was a guess at how long the game needs; reading back replaces the guess
	// with a check, so speed no longer risks a silently mis-typed cell.
	for i := 0; i < n; i++ {
		fillCell(i, krydsordFastCellSettle)
	}
	for pass := 1; pass <= 2; pass++ {
		time.Sleep(250 * time.Millisecond)
		bad, readable := krydsordMismatchedCells(ctx, br, letters[:n])
		if !readable {
			// Can't read letters back from this board's DOM — fall back to a
			// conservative settle rather than trusting the fast pass blindly.
			time.Sleep(1200 * time.Millisecond)
			break
		}
		if len(bad) == 0 {
			break
		}
		fmt.Printf("       %d cell(s) did not take on pass %d — refilling slowly\n", len(bad), pass)
		for _, i := range bad {
			fillCell(i, 120*time.Millisecond)
		}
	}
	fmt.Printf("       filled in %.1fs\n", time.Since(fillStart).Seconds())

	// Screenshot the FILLED grid before checking — the only way to visually tell
	// a wrong-content submission from a right-content/wrong-cell-mapping one
	// after a rejection (previously we only ever screenshot on SUCCESS, so a
	// rejected submission left zero evidence of what actually landed where).
	filledShot := filepath.Join(dataDir, "krydsord-filled-"+time.Now().UTC().Format("20060102-150405")+".png")
	_ = br.Screenshot(ctx, filledShot)
	fmt.Println("       filled-grid screenshot:", filledShot)

	// Click "TJEK LØSNING" by coordinate, exactly like the cells: locate the button
	// with an in-frame eval and send a real mouse click at its centre. This used to
	// go through an accessibility snapshot to find a ref, and on 2026-10-18 that
	// snapshot hung inside the game frame while eval and mouse clicks there worked
	// fine — two 60s stalls that ate the whole submit budget with the grid filled.
	fmt.Println("       clicking Tjek løsning...")
	if bx, by, ok := krydsordButtonCenter(ctx, br, "tjek løsning", "tjek losning"); ok {
		if err := br.MouseClick(ctx, int(ifr.X)+bx, int(ifr.Y)+by); err != nil {
			return reused, fmt.Errorf("click Tjek løsning: %w", err)
		}
	} else {
		// Fallback: the snapshot route, but bounded so it cannot eat the budget.
		snapCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		snap, _ := br.SnapshotInteractive(snapCtx)
		cancel()
		tjekRef := klublotto.FindRefByName(snap, []string{"TJEK LØSNING", "TJEK LOSNING"})
		if tjekRef == "" {
			return reused, fmt.Errorf("click Tjek løsning: button not found in game frame")
		}
		if err := br.Click(ctx, tjekRef); err != nil {
			return reused, fmt.Errorf("click Tjek løsning: %w", err)
		}
	}
	time.Sleep(300 * time.Millisecond) // waitForKrydsordSuccess polls from here

	// Check for the success banner. We're still inside the game frame, so the eval
	// reads the game iframe's body — where "hvor er du vild"/"ordmester" render.
	if ok, detail := waitForKrydsordSuccess(ctx, br); ok {
		fmt.Println("       success detected (in game frame):", detail)
		return reused, nil
	} else if strings.Contains(detail, "ikke løst korrekt") {
		// The game's own rejection overlay — definitively a wrong solution.
		return reused, fmt.Errorf("%w: %s", errKrydsordNotSolved, detail)
	}
	// Fallback: some confirmations ("løste dagens krydsord") surface on the parent
	// page, so switch back to main and check there before declaring failure.
	klublotto.LeaveFrame(br)
	if ok, detail := waitForKrydsordSuccess(ctx, br); ok {
		fmt.Println("       success detected (on parent page):", detail)
		return reused, nil
	} else if strings.Contains(detail, "ikke løst korrekt") {
		return reused, fmt.Errorf("%w: %s", errKrydsordNotSolved, detail)
	} else {
		return reused, fmt.Errorf("Krydsord not confirmed solved: %s", detail)
	}
}

// krydsordSuccessMarkers are Krydsord-SPECIFIC success banners only. NOTE: do
// NOT match "vundet" — the page's permanent footer/nav contains "vundet eller
// tabt", which previously produced a FALSE success on an unsolved board.
// "tillykke"/"dagens lod" are likewise too generic.
// Observed win banners: "Hvor er du vild…", "…Ordmester…", and
// "Rigtig godt arbejde! Du klarede krydsordet med bravur! Det var virkelig
// imponerende, og du får et lod." (2026-06-19).
var krydsordSuccessMarkers = []string{"hvor er du vild", "ordmester", "løste dagens krydsord",
	"rigtig godt arbejde", "klarede krydsordet", "med bravur"}

// krydsordFailureMarkers is the overlay the game shows on a wrong/incomplete
// solution.
var krydsordFailureMarkers = []string{"ikke løst korrekt", "prøv igen", "opgaven er ikke løst"}

func waitForKrydsordSuccess(ctx context.Context, br *browser.Client) (bool, string) {
	success, failure := krydsordSuccessMarkers, krydsordFailureMarkers
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := br.Eval(ctx, `(() => { const t = String(document.body ? (document.body.innerText || document.body.textContent || '') : ''); return JSON.stringify({text:t}); })()`)
		if err == nil {
			var p struct {
				Text string `json:"text"`
			}
			if json.Unmarshal([]byte(raw), &p) == nil {
				low := strings.ToLower(p.Text)
				for _, m := range failure {
					if strings.Contains(low, m) {
						return false, "ikke løst korrekt (" + m + ")"
					}
				}
				for _, m := range success {
					if strings.Contains(low, m) {
						return true, m
					}
				}
			}
		}
		time.Sleep(600 * time.Millisecond)
	}
	return false, "no success banner (board likely not filled or solution wrong)"
}

func pickASCIIFixCell(data klublotto.KrydsordData, grid []string) (klublotto.KrydsordCell, rune) {
	prefer := "ERTASILNØ"
	for _, pref := range prefer {
		for r, rowstr := range grid {
			for c, ch := range []rune(rowstr) {
				if ch == pref {
					if (ch >= 'A' && ch <= 'Z') || ch == 'Æ' || ch == 'Ø' || ch == 'Å' {
						return klublotto.KrydsordCell{Row: r + 1, Col: c + 1}, ch
					}
				}
			}
		}
	}
	for r, rowstr := range grid {
		for c, ch := range []rune(rowstr) {
			if (ch >= 'A' && ch <= 'Z') || ch == 'Æ' || ch == 'Ø' || ch == 'Å' {
				return klublotto.KrydsordCell{Row: r + 1, Col: c + 1}, ch
			}
		}
	}
	return klublotto.KrydsordCell{}, 0
}

// banned lists answers per slot that must never be used — typically words a
// post-rejection review identified as wrong. They seed the same droppedAnswers
// mechanism that already strips dropped dictionary answers from every attempt.
func assembleKrydsordSolutionGrid(ctx context.Context, cfg *config.Config, provider string, data klublotto.KrydsordData, clues []klublotto.KrydsordClue, perSlot map[string][]klublotto.WordCandidate, allClueTexts []string, knownAnswers map[string]string, banned map[string]map[string]bool) ([]string, error) {
	p, err := wordProvider(cfg, provider)
	if err != nil {
		return nil, err
	}
	// Full-grid answer (~44 slots as JSON) needs more room than the shared
	// candidate-list default.
	if or, ok := p.(*llm.OpenRouter); ok {
		or.MaxTokens = defaultOpenRouterMaxTokensGrid
		or.ReasoningEffort = krydsordGridReasoningEffort
	}
	// Ask the model for ONE answer per slot id, NOT the whole grid. Go then
	// places the letters deterministically from each slot's known cells, so the
	// grid dimensions are always correct. Emitting the grid directly produced
	// persistent "row N has 11 columns" / blank-cell errors no retry could fix.
	slots := klublotto.BuildKrydsordSlots(data)
	cluesByID := map[string]klublotto.KrydsordClue{}
	for _, cl := range clues {
		cluesByID[cl.SlotID] = cl
	}
	slotByID := map[string]klublotto.KrydsordSlot{}
	for _, s := range slots {
		slotByID[s.ID] = s
	}

	// Pre-place the deterministic known answers onto the grid as FIXED cells, so
	// every crossing slot inherits the constraint as a letter pattern. cellKey is
	// "r<row>c<col>"; the value is the fixed rune at that cell. REBUILDABLE:
	// when a conflicting dict answer is dropped mid-loop, the fixed cells (and
	// thus every mønster= in the next prompt) must be recomputed — a stale
	// pattern kept pushing the model to preserve the dropped letter (seen live:
	// MATEMATIK "corrected" to the non-word MATEMDTIK to match an untrusted D).
	cellKey := func(r, c int) string { return fmt.Sprintf("r%dc%d", r, c) }
	fixed := map[string]rune{}
	rebuildFixed := func() {
		fixed = map[string]rune{}
		for id, ans := range knownAnswers {
			s, ok := slotByID[id]
			if !ok {
				continue
			}
			rs := []rune(ans)
			if len(rs) != len(s.Cells) {
				continue
			}
			for i, cell := range s.Cells {
				k := cellKey(cell.Row, cell.Col)
				if ex, seen := fixed[k]; seen && ex != rs[i] {
					continue // two known answers disagree (mapping/curation error) — keep first
				}
				fixed[k] = rs[i]
			}
		}
	}
	rebuildFixed()

	// Slots whose untrusted dict answer was dropped mid-loop. droppedSlots are
	// 1-letter slots fully ceded to the crossing word (never re-asked).
	// droppedAnswers records the rejected word(s) per slot so no later prompt,
	// parse, or repair can re-instate them: the model otherwise re-proposes the
	// familiar answer and "fixes" the CROSSING word into a non-word instead
	// (seen live 2026-07-14: dict MÅNEFASE→NY dropped, model re-answered NY and
	// turned EVIGHED's ÆON into YON; the crossings already spelled the correct
	// alternative NÆ).
	droppedSlots := map[string]bool{}
	droppedAnswers := map[string]map[string]bool{}
	for id, words := range banned {
		droppedAnswers[id] = map[string]bool{}
		for w := range words {
			droppedAnswers[id][klublotto.NormalizeDanishLetters(w)] = true
		}
	}

	// fitToKnown swaps any answer that clashes with a trusted dictionary answer
	// for one of that slot's own candidates which agrees with all its crossings
	// (see klublotto.KrydsordFitToFixed). Run after every forcing of
	// knownAnswers, so a model that ignores a pattern doesn't cost us the
	// dictionary word.
	fitToKnown := func(answers map[string]string) {
		fixedIDs := map[string]bool{}
		for id := range knownAnswers {
			fixedIDs[id] = true
		}
		cands := map[string][]string{}
		for id, cs := range perSlot {
			for _, c := range cs {
				if a := klublotto.NormalizeDanishLetters(c.Answer); !droppedAnswers[id][a] {
					cands[id] = append(cands[id], a)
				}
			}
		}
		for _, sw := range klublotto.KrydsordFitToFixed(slots, answers, fixedIDs, cands) {
			fmt.Printf("       [assemble] %s=%s clashes with a dictionary answer — using its candidate %s, which fits every crossing\n", sw.ID, sw.From, sw.To)
		}
	}

	// slotPattern returns the crossing pattern for a slot ("." = unknown), plus
	// the count of fixed letters in it. matchesPattern tests a candidate rune-wise.
	slotPattern := func(s klublotto.KrydsordSlot) (string, int) {
		var pb strings.Builder
		known := 0
		for _, cell := range s.Cells {
			if r, ok := fixed[cellKey(cell.Row, cell.Col)]; ok {
				pb.WriteRune(r)
				known++
			} else {
				pb.WriteRune('.')
			}
		}
		return pb.String(), known
	}
	matchesPattern := func(word, pat string) bool {
		wr, pr := []rune(word), []rune(pat)
		if len(wr) != len(pr) {
			return false
		}
		for i := range pr {
			if pr[i] != '.' && pr[i] != wr[i] {
				return false
			}
		}
		return true
	}

	buildPrompt := func() string {
		var b strings.Builder
		fmt.Fprintf(&b, "Løs dette danske krydsord (clues-in-squares). VÆLG for HVER slot ét dansk svar med PRÆCIS den angivne længde, så bogstaverne passer ved ALLE krydsninger (celler delt mellem to slots skal have samme bogstav).\n")
		fmt.Fprintf(&b, "Alle svar SKAL være DANSKE ord (som i Den Danske Ordbog) eller danske forkortelser/romertal. Brug ALDRIG norske, svenske eller engelske former — fx er en uge på dansk UGE, IKKE det norske UKE. Tjek hvert svar: er det stavet som på dansk?\n")
		fmt.Fprintf(&b, "Billedledetråde står som engelske beskrivelser (fx \"grill\", \"t-shirt\", \"turnip\", \"desk lamp\") — svar med det danske ord for tingen (GRILL, TSHIRT, ROE, LAMPE).\n")
		if len(allClueTexts) > 0 {
			fmt.Fprintf(&b, "Alle synlige ledetråde (OCR-tildelingen pr. slot kan være unøjagtig): %q\n", allClueTexts)
		}
		fmt.Fprintf(&b, "\nSlots (id, retning, længde, ledetråd, celler r<row>c<col>, kandidater):\n")
		for _, s := range slots {
			cl := cluesByID[s.ID]
			// Skip speculative 1-letter slots that got no clue from vision (or whose
			// untrusted clue was dropped mid-loop) — their single cell is already
			// fixed by the crossing word, and asking the LLM to "answer" them only
			// invites a wrong letter that conflicts.
			if s.Length == 1 && strings.TrimSpace(cl.Clue) == "" {
				continue
			}
			pat, known := slotPattern(s)
			var candList []string
			for _, c := range perSlot[s.ID] {
				a := klublotto.NormalizeDanishLetters(c.Answer)
				if len([]rune(a)) == s.Length {
					candList = append(candList, a)
				}
			}
			// If crossings fix some letters, prefer candidates that match the pattern.
			// Only narrow when at least one survives — never starve a slot to zero.
			if known > 0 {
				var keep []string
				for _, a := range candList {
					if matchesPattern(a, pat) {
						keep = append(keep, a)
					}
				}
				if len(keep) > 0 {
					candList = keep
				}
			}
			cellIDs := make([]string, 0, len(s.Cells))
			for _, cell := range s.Cells {
				cellIDs = append(cellIDs, cellKey(cell.Row, cell.Col))
			}
			ban := ""
			if fw := droppedAnswers[s.ID]; len(fw) > 0 {
				words := make([]string, 0, len(fw))
				for w := range fw {
					words = append(words, w)
				}
				sort.Strings(words)
				ban = fmt.Sprintf(" IKKE=%v", words)
			}
			clueText := cl.Clue
			kind := ""
			if cl.IsImage {
				// Spell out that this clue is a picture so the model translates the
				// depicted object instead of treating the description as a literal word.
				if clueText != "" {
					clueText = "an image of a " + clueText
				}
				kind = " BILLEDE"
			}
			patHint := ""
			if known > 0 {
				// Show the fixed-letter pattern so the model picks a crossing-consistent word.
				patHint = fmt.Sprintf(" mønster=%s", pat)
			}
			fmt.Fprintf(&b, "- %s %s len=%d clue=%q%s%s%s cells=%s cands=%v\n", s.ID, s.Direction, s.Length, clueText, kind, patHint, ban, strings.Join(cellIDs, ","), candList)
		}
		if len(fixed) > 0 {
			fmt.Fprintf(&b, "\nVIGTIGT: 'mønster' viser bogstaver der ALLEREDE er fastlagt af krydsende ord (. = ukendt). Dit svar for sådan et slot SKAL matche mønsteret nøjagtigt på de kendte positioner.\n")
		}
		if len(droppedAnswers) > 0 {
			fmt.Fprintf(&b, "VIGTIGT: 'IKKE=' angiver afviste svar der er FORKERTE i denne opgave (mange ledetråde har flere gyldige svar). Vælg et ANDET dansk ord til det slot — og lad være med at ændre de KRYDSENDE ord for at redde et afvist svar.\n")
		}
		b.WriteString("\nReturnér KUN JSON: {\"answers\":{\"A1\":\"ORD\",\"D1\":\"ORD\", ...}} med ét svar pr. slot-id ovenfor. Kun bogstaver (ÆØÅ tilladt), ingen mellemrum/tegn. INGEN markdown.\n")
		return b.String()
	}
	basePrompt := buildPrompt()

	// Surface the exact assembler prompt — including the per-slot `mønster=` patterns
	// derived from the fixed 1-letter clues (e.g. ILT=O making D1 BILLEDE `_______O__`)
	// — so it can be inspected. Saved to a file and echoed to the console.
	promptPath := filepath.Join(cfg.DataDir, "krydsord-assemble-prompt.txt")
	_ = os.WriteFile(promptPath, []byte(basePrompt), 0o644)
	fmt.Printf("       [assemble] prompt (%d chars) saved: %s\n", len(basePrompt), promptPath)
	if os.Getenv("KLUBLOTTO_DEBUG") != "" {
		fmt.Println("       ---- assembler prompt ----")
		for _, ln := range strings.Split(strings.TrimRight(basePrompt, "\n"), "\n") {
			fmt.Println("       | " + ln)
		}
		fmt.Println("       ---- end prompt ----")
	}

	// Retry, feeding back which slots are missing or which crossings conflict.
	// A reasoning model at medium effort can think past 3 minutes on a 40+ slot
	// grid (seen live: attempt 1 "context deadline exceeded"). Give each attempt
	// 300s, and after a TIMEOUT drop to reasoning effort=low for the remaining
	// attempts so they answer within budget — the dictionary already pre-fixes
	// several slots and seeds candidates, so low effort is usually enough.
	const maxAttempts = 3
	const attemptTimeout = 300 * time.Second
	// Upper bound on how many disagreeing slots targeted repair will take on. Far
	// enough above a typical few-bad-words grid to catch it, low enough that a
	// wholesale-wrong attempt still falls through to a full retry.
	const maxRepairSlots = 12
	var lastErr error
	// The previous attempt's answers, so a retry can be told which letters the
	// crossings already corroborated instead of starting from a blank slate.
	var prevAnswers map[string]string
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		// Rebuild from the CURRENT knownAnswers/clues — a stale prompt carries
		// mønster= patterns for dict answers that were dropped as untrusted.
		rebuildFixed()
		prompt := buildPrompt()
		if lastErr != nil {
			prompt += fmt.Sprintf("\nForrige forsøg var forkert: %v\nRet svarene: hvert slot skal have et svar med korrekt længde, og delte celler skal have samme bogstav.\n", lastErr)
			// Tell the retry which letters the previous attempt already got RIGHT.
			// Without this the model re-derives the whole grid from the clues and
			// happily discards a well-corroborated word: on 2026-09-06 it replaced
			// A1=ØVELSESAL — whose Ø, V, E and L were each confirmed by a different
			// crossing down — with SPILLEHAL, which contradicts all four. Only
			// letters both sides of a crossing agree on are asserted; disputed
			// cells stay '.' so the model is still free to fix what is actually
			// broken.
			if agreed := confirmedPatternLines(slots, prevAnswers); agreed != "" {
				prompt += "\nDisse bogstaver er BEKRÆFTET af krydsende ord i forrige forsøg — svaret for hvert slot SKAL matche mønsteret ('.' = frit):\n" + agreed
			}
		}
		modelCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		raw, genErr := p.GenerateJSON(modelCtx, prompt, 0.05)
		cancel()
		if genErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err() // interrupted (Ctrl-C) — don't churn retries on a dead context
			}
			lastErr = genErr
			fmt.Printf("       [assemble] attempt %d/%d: model error: %v\n", attempt, maxAttempts, genErr)
			if or, ok := p.(*llm.OpenRouter); ok && or.ReasoningEffort != "low" &&
				(errors.Is(genErr, context.DeadlineExceeded) || strings.Contains(genErr.Error(), "context deadline")) {
				cp := *or
				cp.ReasoningEffort = "low"
				p = &cp
				fmt.Println("       [assemble] timeout — dropping to reasoning effort=low for the retry")
			}
			continue
		}
		_ = os.WriteFile(filepath.Join(cfg.DataDir, "krydsord-assemble-raw.txt"), []byte(raw), 0o644)
		answers, parseErr := klublotto.ParseKrydsordAnswerMap(raw)
		if parseErr != nil || len(answers) == 0 {
			lastErr = fmt.Errorf("parse per-slot answers: %v", parseErr)
			fmt.Printf("       [assemble] attempt %d/%d: %v\n", attempt, maxAttempts, lastErr)
			continue
		}
		// Force the deterministic known answers: the dictionary is trusted over the
		// model, so a 1-letter abbreviation (or other curated answer) is never lost
		// to a model hallucination. Any resulting crossing conflict is a real signal
		// the model's crossing word is wrong, which the retry then corrects.
		for id, ans := range knownAnswers {
			answers[id] = ans
		}
		// Scrub slots whose untrusted answer was dropped — their cell belongs to
		// the crossing word now; the model re-answering them (e.g. from its own
		// clue knowledge: VITAMIN → D) would just recreate the conflict.
		for id := range droppedSlots {
			delete(answers, id)
		}
		// And scrub any re-proposal of a dropped answer for a multi-letter slot
		// (the model's own prior keeps suggesting it — MÅNEFASE→NY). Removing it
		// lets the crossings decide those cells instead.
		for id, fw := range droppedAnswers {
			if a, ok := answers[id]; ok && fw[klublotto.NormalizeDanishLetters(a)] {
				fmt.Printf("       [assemble] %s=%s re-proposes the dropped untrusted answer — removing (crossings decide)\n", id, a)
				delete(answers, id)
			}
		}
		fitToKnown(answers)
		// Echo the answers used this attempt (model's + forced dictionary answers).
		ids := make([]string, 0, len(answers))
		for id := range answers {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		fmt.Printf("       [assemble] attempt %d answers:\n", attempt)
		for _, id := range ids {
			tag := ""
			if _, ok := knownAnswers[id]; ok {
				tag = " (dict)"
			}
			fmt.Printf("       | %-4s %s%s\n", id, answers[id], tag)
		}
		grid, conflicts := klublotto.BuildKrydsordGridFromSlotAnswers(data, slots, answers)
		check := klublotto.ValidateKrydsordAnswerGrid(data, grid)
		if check.OK && check.FilledN == check.AnswerN && len(conflicts) == 0 {
			if attempt > 1 {
				fmt.Printf("       [assemble] consistent solution on attempt %d/%d\n", attempt, maxAttempts)
			}
			return grid, nil
		}

		// Near-miss repair: the grid is fully filled but a few crossings disagree
		// (e.g. A10=OL where D1/D3 demand E,M → A10 should be EM). Re-prompting all
		// 75 cells is slow and the model tends to regress; instead ask it to fix ONLY
		// the conflicting slots, telling it the exact letters their crossings demand.
		// Gate on how many SLOTS disagree, not how many cells do. A single wrong
		// long word collides with every word it crosses, so a handful of bad
		// answers routinely produces 20+ cell conflicts — the old `len(conflicts)
		// <= 8` cap then skipped targeted repair exactly when the grid was most
		// nearly right. On the 2026-09-06 puzzle 23 cell conflicts came from a
		// few slots, and skipping repair sent it into a whole-grid retry that
		// discarded the correct A1 (ØVELSESAL → SPILLEHAL).
		involvedSlots, _ := klublotto.KrydsordConflictSlots(slots, answers)
		if check.FilledN == check.AnswerN && len(conflicts) > 0 && len(involvedSlots) <= maxRepairSlots {
			// A dict answer that participates in a crossing conflict is likely WRONG
			// for this puzzle — e.g. an ambiguous short clue (FUGL→ØRN, or VITAMIN
			// where A and D are both valid answers) whose only learned answer isn't
			// today's. Stop trusting it EVERYWHERE: drop it from knownAnswers, purge
			// it from the slot's candidate list, and for a 1-letter slot cede the
			// cell to the crossing word entirely (blank the clue so no later prompt
			// re-asks it, and remove its answer). Half-dropping it (knownAnswers
			// only) left the stale letter in the retry prompt's mønster= patterns
			// and in cands=[…], which pushed the model to "fix" the crossing WORD
			// instead — turning MATEMATIK into the non-word MATEMDTIK.
			//
			// Drop the most-contradicted dictionary answers first and re-check
			// before dropping more: a dict answer whose only clash is with a worse
			// dict answer stays (2026-11-30: SÆT=GIB clashed at all 3 cells, FURE=KEL
			// only where it met GIB — dropping both lost the right KEL).
			if involved, _ := klublotto.KrydsordConflictSlots(slots, answers); len(involved) > 0 {
				droppedNow := false
				for {
					fixedIDs := map[string]bool{}
					for id := range knownAnswers {
						fixedIDs[id] = true
					}
					worst := klublotto.KrydsordMostContradictedFixed(slots, answers, fixedIDs)
					if len(worst) == 0 {
						break
					}
					for _, id := range worst {
						ans := knownAnswers[id]
						fmt.Printf("       [assemble] dropping dict answer %s=%s — it conflicts with the crossings (untrusted for this puzzle)\n", id, ans)
						delete(knownAnswers, id)
						if droppedAnswers[id] == nil {
							droppedAnswers[id] = map[string]bool{}
						}
						droppedAnswers[id][ans] = true
						// Purge the untrusted answer from the slot's candidates.
						var keep []klublotto.WordCandidate
						for _, c := range perSlot[id] {
							if klublotto.NormalizeDanishLetters(c.Answer) != ans {
								keep = append(keep, c)
							}
						}
						perSlot[id] = keep
						// Remove the forced answer entirely — the crossing words own the
						// slot's cells now, and the re-validate below checks whether they
						// already spell a consistent grid (MÅNEFASE: crossings gave N+Æ
						// = NÆ, the correct alternative to the dropped NY).
						delete(answers, id)
						if s, okS := slotByID[id]; okS && s.Length == 1 {
							cl := cluesByID[id]
							cl.Clue, cl.IsImage = "", false
							cluesByID[id] = cl
							droppedSlots[id] = true
							fmt.Printf("       [assemble] %s is a 1-letter slot — ceding its cell to the crossing word\n", id)
						}
						droppedNow = true
					}
					// A crossing that only clashed with a dropped answer may now be
					// free to take a candidate that fits the remaining ones.
					fitToKnown(answers)
				}
				// The drop alone may fully resolve the grid (the crossing word was
				// right all along) — re-validate before burning a repair call.
				if droppedNow {
					g2, c2 := klublotto.BuildKrydsordGridFromSlotAnswers(data, slots, answers)
					chk2 := klublotto.ValidateKrydsordAnswerGrid(data, g2)
					if chk2.OK && chk2.FilledN == chk2.AnswerN && len(c2) == 0 {
						fmt.Printf("       [assemble] resolved by dropping the untrusted dict answer(s) (after attempt %d)\n", attempt)
						return g2, nil
					}
					grid, conflicts, check = g2, c2, chk2 // carry the improved state forward
				}
			}
			if repaired, ok := repairKrydsordConflictsLLM(ctx, p, slots, cluesByID, perSlot, answers); ok {
				for id, ans := range knownAnswers {
					repaired[id] = ans // remaining trusted dict answers stay authoritative
				}
				for id := range droppedSlots {
					delete(repaired, id) // ceded cells stay with the crossing word
				}
				for id, fw := range droppedAnswers {
					if a, ok := repaired[id]; ok && fw[klublotto.NormalizeDanishLetters(a)] {
						delete(repaired, id) // repair re-proposed a dropped answer — crossings decide
					}
				}
				fitToKnown(repaired)
				g2, c2 := klublotto.BuildKrydsordGridFromSlotAnswers(data, slots, repaired)
				chk2 := klublotto.ValidateKrydsordAnswerGrid(data, g2)
				if chk2.OK && chk2.FilledN == chk2.AnswerN && len(c2) == 0 {
					fmt.Printf("       [assemble] resolved by targeted conflict repair (after attempt %d)\n", attempt)
					return g2, nil
				}
				if len(c2) < len(conflicts) {
					// Improved but not perfect — carry it into the next whole-grid retry.
					answers, grid, conflicts = repaired, g2, c2
					fmt.Printf("       [assemble] targeted repair reduced conflicts to %d\n", len(c2))
				}
			}
		}

		errs := append([]string{}, check.Errors...)
		errs = append(errs, conflicts...)
		if len(errs) > 8 {
			errs = append(errs[:8], "…")
		}
		lastErr = fmt.Errorf("filled %d/%d answer cells, %d crossing conflicts: %v", check.FilledN, check.AnswerN, len(conflicts), errs)
		prevAnswers = answers
		fmt.Printf("       [assemble] attempt %d/%d invalid: %v\n", attempt, maxAttempts, lastErr)
	}
	return nil, fmt.Errorf("krydsord assembly failed after %d attempts: %w", maxAttempts, lastErr)
}

// krydsordAnswerBoard renders the solved grid as a compact, monospaced board for
// the daily ledger: a header of column numbers, a separator, then each row
// labelled A, B, C… The all-blocked outer frame (the vendor's 1-indexed border
// row/column) is cropped away by clipping to the bounding box of letter cells, so
// the meaningless leading "."-only row and column drop out; interior blocked
// cells stay as ".". Each line is wrapped in backticks and joined with <br> so it
// renders as aligned monospace inside a Markdown table cell. The column separator
// is "│" (U+2502, box drawing) — NOT an ASCII "|", which would split the cell.
//
// Every line is deliberately kept free of line-break opportunities so GitHub's
// table renderer can't wrap the grid mid-row when a long Notes cell squeezes the
// Answer column (seen 2026-07-22/07-25: "* │ 123456789" split after the space and
// the "----" separator broke at its hyphens). GitHub tables are `width:max-content;
// max-width:100%; overflow:auto`, so an atomic (unbreakable) cell forces a
// horizontal scrollbar instead of a squeezed, wrapped grid. Two rules keep the
// lines atomic: (1) NO spaces — a space is a break point, so the row label abuts
// the "│" and the cells with no padding; (2) the separator uses box-drawing "─"
// (U+2500), not ASCII "-" (a hyphen is a break point). Digits, letters, "." and
// the box-drawing glyphs carry no break opportunities, so each row stays on one
// line at any column width.
func krydsordAnswerBoard(g []string) string {
	rows := make([][]rune, len(g))
	width := 0
	for i, r := range g {
		rows[i] = []rune(r)
		if len(rows[i]) > width {
			width = len(rows[i])
		}
	}
	cellAt := func(r, c int) rune {
		if r < 0 || r >= len(rows) || c < 0 || c >= len(rows[r]) {
			return '.'
		}
		return rows[r][c]
	}
	isLetter := func(ch rune) bool { return ch != '.' && ch != ' ' && ch != 0 }

	// Clip to the bounding box of letter cells (drops fully-blocked edges).
	minR, maxR, minC, maxC := len(rows), -1, width, -1
	for r := range rows {
		for c := 0; c < width; c++ {
			if isLetter(cellAt(r, c)) {
				if r < minR {
					minR = r
				}
				if r > maxR {
					maxR = r
				}
				if c < minC {
					minC = c
				}
				if c > maxC {
					maxC = c
				}
			}
		}
	}
	if maxR < 0 { // no letters at all — fall back to a plain join
		return strings.Join(g, " / ")
	}
	cropW := maxC - minC + 1

	var lines []string
	var hdr strings.Builder
	hdr.WriteString("*│") // no spaces: keep the line atomic (see the function doc)
	for c := 0; c < cropW; c++ {
		hdr.WriteByte(byte('0' + (c+1)%10))
	}
	lines = append(lines, hdr.String())
	lines = append(lines, "─┼"+strings.Repeat("─", cropW)) // box-drawing, not ASCII '-'
	for r := minR; r <= maxR; r++ {
		var sb strings.Builder
		sb.WriteString(krydsordRowLabel(r - minR))
		sb.WriteString("│")
		for c := minC; c <= maxC; c++ {
			ch := cellAt(r, c)
			if !isLetter(ch) {
				ch = '.'
			}
			sb.WriteRune(ch)
		}
		lines = append(lines, sb.String())
	}
	for i, ln := range lines {
		lines[i] = "`" + ln + "`"
	}
	return strings.Join(lines, "<br>")
}

// krydsordRowLabel maps a 0-based row index to A, B, C… (puzzles are far smaller
// than 26 rows; beyond that it falls back to the 1-based number).
func krydsordRowLabel(i int) string {
	if i >= 0 && i < 26 {
		return string(rune('A' + i))
	}
	return fmt.Sprintf("%d", i+1)
}

// repairKrydsordConflictsLLM asks the model to correct ONLY the slots involved in
// crossing conflicts, given the exact letters each one's crossings demand. This is
// a small, fast prompt (a handful of slots) instead of re-emitting the whole grid.
// Returns a full answers map (a copy with the corrected slots overwritten) and
// whether the call produced any change.
func repairKrydsordConflictsLLM(ctx context.Context, p llm.JSONGenerator, slots []klublotto.KrydsordSlot, cluesByID map[string]klublotto.KrydsordClue, perSlot map[string][]klublotto.WordCandidate, answers map[string]string) (map[string]string, bool) {
	involved, patternByID := klublotto.KrydsordConflictSlots(slots, answers)
	if len(involved) == 0 {
		return nil, false
	}
	// The repair is a tiny constrained pick — cap reasoning effort. p is SHARED
	// with the assembler's retries, so clone before mutating.
	if or, ok := p.(*llm.OpenRouter); ok {
		cp := *or
		cp.ReasoningEffort = "low"
		p = &cp
	}
	byID := map[string]klublotto.KrydsordSlot{}
	for _, s := range slots {
		byID[s.ID] = s
	}
	var b strings.Builder
	b.WriteString("Dette danske krydsord er NÆSTEN løst, men nogle krydsende ord er uenige om bogstaver i delte celler. RET KUN nedenstående slots, så hvert svar matcher 'mønster' (bogstaver fastlagt af de KRYDSENDE ord; . = frit). Vælg om nødvendigt et andet dansk ord der både passer ledetråden OG mønsteret. Behold alle andre svar uændret.\n")
	b.WriteString("Svarene SKAL være DANSKE ord (som i Den Danske Ordbog) — ALDRIG norske, svenske eller engelske former (fx UGE, ikke det norske UKE).\n\n")
	for _, id := range involved {
		s := byID[id]
		cl := cluesByID[id]
		clueText := cl.Clue
		if cl.IsImage && clueText != "" {
			clueText = "an image of a " + clueText
		}
		var cands []string
		for _, c := range perSlot[id] {
			cand := klublotto.NormalizeDanishLetters(c.Answer)
			if len([]rune(cand)) == s.Length && klublotto.KrydsordMatchesPattern(cand, patternByID[id]) {
				cands = append(cands, cand)
			}
		}
		fmt.Fprintf(&b, "- %s len=%d clue=%q nu=%s mønster=%s mulige=%v\n", id, s.Length, clueText, answers[id], patternByID[id], cands)
	}
	b.WriteString("\nReturnér KUN JSON: {\"answers\":{\"A1\":\"ORD\", ...}} med rettede svar for KUN ovenstående slots. Kun bogstaver (ÆØÅ), ingen mellemrum/tegn. INGEN markdown.\n")

	fmt.Printf("       [repair] asking model to fix %d conflicting slot(s): %v\n", len(involved), involved)
	modelCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	raw, err := p.GenerateJSON(modelCtx, b.String(), 0.05)
	cancel()
	if err != nil {
		fmt.Printf("       [repair] model error: %v\n", err)
		return nil, false
	}
	fixed, perr := klublotto.ParseKrydsordAnswerMap(raw)
	if perr != nil || len(fixed) == 0 {
		return nil, false
	}
	out := map[string]string{}
	for id, a := range answers {
		out[id] = a
	}
	changed := false
	for id, a := range fixed {
		a = klublotto.NormalizeDanishLetters(a)
		if a != "" && out[id] != a {
			out[id] = a
			changed = true
		}
	}
	return out, changed
}

// confirmedPatternLines renders the letters of the previous attempt that the
// crossings corroborate, as one "ID: mønster" line per slot, for feeding back
// into a whole-grid retry. Slots with nothing confirmed are omitted, so the
// block stays short even on a large grid. Returns "" when there is nothing to
// assert, in which case the caller adds no section at all.
func confirmedPatternLines(slots []klublotto.KrydsordSlot, answers map[string]string) string {
	if len(answers) == 0 {
		return ""
	}
	pats := klublotto.KrydsordAgreedPatterns(slots, answers)
	ids := make([]string, 0, len(pats))
	for id, pat := range pats {
		if klublotto.KrydsordAgreementScore(pat) > 0 {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return ""
	}
	sort.Strings(ids)
	var b strings.Builder
	for _, id := range ids {
		fmt.Fprintf(&b, "  %s: %s\n", id, pats[id])
	}
	return b.String()
}

// krydsordRejectRetries is how many review-and-resubmit rounds a rejected grid
// gets. Each round costs one review call plus a re-assembly, and a grid that is
// still wrong after two focused rounds is unlikely to be saved by a third.
const krydsordRejectRetries = 2

// krydsordSlotAnswers reads every slot's answer back out of a solved grid.
// Slots whose cells fall outside the grid are omitted.
func krydsordSlotAnswers(data klublotto.KrydsordData, grid []string) map[string]string {
	out := map[string]string{}
	for _, s := range klublotto.BuildKrydsordSlots(data) {
		var ans []rune
		for _, cell := range s.Cells {
			if cell.Row-1 < 0 || cell.Row-1 >= len(grid) {
				break
			}
			row := []rune(grid[cell.Row-1])
			if cell.Col-1 < 0 || cell.Col-1 >= len(row) {
				break
			}
			ans = append(ans, row[cell.Col-1])
		}
		if len(ans) == s.Length {
			out[s.ID] = string(ans)
		}
	}
	return out
}

// reviewKrydsordAnswers asks the model to audit a rejected grid slot by slot and
// returns the slots it judges wrong, each with alternative answers to try.
//
// The assembler optimises for a consistent grid, and a consistent grid can
// still contain invented words that happen to cross well (ISNAP, GISEN). That
// is a different question from "does this fit", so it gets its own call, asked
// directly: is each answer a real Danish word, and does it answer its clue?
//
// Each answer of 4+ letters is first looked up in Den Danske Ordbog and the
// result is given to the reviewer as evidence, not as a verdict — DDO lacks
// many inflected forms, and a missing entry alone must not condemn a correct
// answer (it reported FLITTIGLISE missing on 2026-08-31). Returns nil if the
// review call fails or flags nothing.
func reviewKrydsordAnswers(ctx context.Context, cfg *config.Config, provider string, clues []klublotto.KrydsordClue, answers map[string]string) map[string][]string {
	type item struct {
		id, clue, answer string
		length           int
		inDDO            string
	}
	var items []item
	for _, cl := range clues {
		a, ok := answers[cl.SlotID]
		if !ok || strings.TrimSpace(cl.Clue) == "" {
			continue
		}
		clue := cl.Clue
		if cl.IsImage {
			clue = "billede af " + clue
		}
		items = append(items, item{id: cl.SlotID, clue: clue, answer: a, length: cl.Length})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].id < items[j].id })

	// DDO lookups, bounded in parallel so ~40 slots take seconds, not minutes.
	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)
	for i := range items {
		if len([]rune(items[i].answer)) < 4 {
			continue // short answers are mostly abbreviations DDO won't have
		}
		wg.Add(1)
		go func(it *item) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			lctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			if found, err := klublotto.CheckOrdnet(lctx, it.answer); err == nil {
				if found {
					it.inDDO = "ja"
				} else {
					it.inDDO = "NEJ"
				}
			}
		}(&items[i])
	}
	wg.Wait()

	var b strings.Builder
	b.WriteString("Et dansk krydsord blev udfyldt, men Danske Spil AFVISTE løsningen: mindst ét svar er forkert, selvom alle krydsninger passer sammen.\n")
	b.WriteString("Gennemgå hvert svar. Markér et svar som forkert hvis (a) det ikke er et rigtigt dansk ord eller en gængs forkortelse, eller (b) det ikke er et rimeligt svar på ledetråden.\n")
	b.WriteString("'DDO' angiver om ordet findes som opslag i Den Danske Ordbog. NEJ er et stærkt tegn på et opdigtet ord, men bøjningsformer (fx bestemt form, flertal) mangler ofte i DDO, så vurdér selv.\n")
	b.WriteString("Vær præcis: markér kun svar du mener er forkerte. Foreslå for hvert op til 3 rigtige danske ord med PRÆCIS samme længde.\n\n")
	for _, it := range items {
		ddo := it.inDDO
		if ddo == "" {
			ddo = "-"
		}
		fmt.Fprintf(&b, "%s | ledetråd: %s | længde %d | svar: %s | DDO: %s\n", it.id, it.clue, it.length, it.answer, ddo)
	}
	b.WriteString("\nSvar med præcis dette JSON (ingen anden tekst):\n")
	b.WriteString(`{"wrong":[{"slot":"D14","answer":"SILE","reason":"kort begrundelse","alternatives":["ORD1","ORD2"]}]}`)

	raw, err := wordCandidatesRawJSON(ctx, cfg, provider, b.String())
	if err != nil {
		fmt.Printf("       answer review failed: %v\n", err)
		return nil
	}
	var res struct {
		Wrong []struct {
			Slot         string   `json:"slot"`
			Answer       string   `json:"answer"`
			Reason       string   `json:"reason"`
			Alternatives []string `json:"alternatives"`
		} `json:"wrong"`
	}
	if err := json.Unmarshal([]byte(klublotto.ExtractJSONObject(raw)), &res); err != nil {
		fmt.Printf("       answer review unparseable: %v\n", err)
		return nil
	}
	lengths := map[string]int{}
	for _, it := range items {
		lengths[it.id] = it.length
	}
	out := map[string][]string{}
	for _, w := range res.Wrong {
		n, ok := lengths[w.Slot]
		if !ok {
			continue // reviewer named a slot that does not exist
		}
		var alts []string
		for _, a := range w.Alternatives {
			a = klublotto.NormalizeDanishLetters(a)
			if len([]rune(a)) == n && a != answers[w.Slot] {
				alts = append(alts, a)
			}
		}
		out[w.Slot] = alts
		fmt.Printf("       ✗ %s=%s — %s (try: %s)\n", w.Slot, answers[w.Slot], w.Reason, strings.Join(alts, ", "))
	}
	return out
}

// krydsordFastCellSettle is the pause between selecting a cell and typing into
// it on the fast pass. Small on purpose: krydsordMismatchedCells checks the
// result afterwards, and any cell that did not take is redone slowly.
const krydsordFastCellSettle = 15 * time.Millisecond

// krydsordMismatchedCells reads the letters currently shown in the board's
// answer cells (same row-major order the fill uses) and returns the indexes
// whose letter differs from want. readable is false when the cells expose no
// letters at all, so the caller can tell "all wrong" from "can't check".
func krydsordMismatchedCells(ctx context.Context, br *browser.Client, want []string) (bad []int, readable bool) {
	raw, err := br.Eval(ctx, `JSON.stringify((()=>{const cs=Array.from(document.querySelectorAll(".cell"));const p=cs.map(c=>{const r=c.getBoundingClientRect();return {t:parseFloat(c.style.top)||r.y,l:parseFloat(c.style.left)||r.x,v:((c.querySelector("input")||{}).value||c.innerText||c.textContent||"").trim().toUpperCase()};});p.sort((a,b)=>Math.abs(a.t-b.t)>5?a.t-b.t:a.l-b.l);return p.map(o=>o.v);})())`)
	if err != nil {
		return nil, false
	}
	var got []string
	if json.Unmarshal([]byte(raw), &got) != nil || len(got) < len(want) {
		return nil, false
	}
	any := false
	for i, w := range want {
		g := []rune(got[i])
		if len(g) > 0 {
			any = true
		}
		// A cell may also carry a clue number; the typed letter is its last rune.
		if len(g) == 0 || string(g[len(g)-1]) != strings.ToUpper(w) {
			bad = append(bad, i)
		}
	}
	if !any {
		return nil, false
	}
	return bad, true
}

// krydsordButtonCenter finds a button in the current frame whose text matches
// one of names (case-insensitive) and returns its centre in frame coordinates.
func krydsordButtonCenter(ctx context.Context, br *browser.Client, names ...string) (x, y int, ok bool) {
	raw, err := br.Eval(ctx, `JSON.stringify(Array.from(document.querySelectorAll("button,[role=button],a")).map(b=>{const r=b.getBoundingClientRect();return {t:(b.innerText||b.textContent||"").trim().toLowerCase(),x:Math.round(r.x+r.width/2),y:Math.round(r.y+r.height/2),w:r.width};}))`)
	if err != nil {
		return 0, 0, false
	}
	var btns []struct {
		T string  `json:"t"`
		X int     `json:"x"`
		Y int     `json:"y"`
		W float64 `json:"w"`
	}
	if json.Unmarshal([]byte(raw), &btns) != nil {
		return 0, 0, false
	}
	for _, b := range btns {
		if b.W <= 0 {
			continue // hidden
		}
		for _, n := range names {
			if strings.Contains(b.T, n) {
				return b.X, b.Y, true
			}
		}
	}
	return 0, 0, false
}

// krydsordGridReasoningEffort is the reasoning effort for the full-grid solve,
// overriding the global OPENROUTER_REASONING_EFFORT (default "medium").
//
// "medium" was chosen in July to stop the then gemini-pro from thinking past its
// timeout. The ~google/gemini-pro-latest alias has since moved to
// google/gemini-4-argon, which at "medium" does not reason at all — it returns
// the JSON straight away. Measured on the 2026-10-19 grid with the identical
// saved prompt: "medium" took 17s and 280 completion tokens and left 7 crossing
// conflicts (non-words like HUMA, ORNEN, ILløb); "high" took 47s and 4,982 tokens
// and produced a fully consistent grid, including OKSER, which was not even in
// that slot's candidate list. Interlocking 40+ slots is the one step that needs
// the model to actually think, and it fits comfortably in the 300s attempt budget.
const krydsordGridReasoningEffort = "high"
