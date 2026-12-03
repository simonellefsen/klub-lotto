package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/simonellefsen/klub-lotto/internal/browser"
	"github.com/simonellefsen/klub-lotto/internal/config"
	"github.com/simonellefsen/klub-lotto/internal/klublotto"
)

// runKuglejagten plays Dagens Kuglejagten: open the game, read the board from
// its accessible grid, start, then for every tap plan on the board as it is
// (the refills are unknown, so the planner samples them), click the group's
// ball, and check the page took the tap and scored what we expected. The game
// ends itself after its last tap; the result dialog's score goes to the ledger.
func runKuglejagten(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("kuglejagten", flag.ContinueOnError)
	headlessFlag := fs.Bool("headless", false, "force headless browser")
	dryRun := fs.Bool("dry-run", false, "read the board and print the first tap's ranking; start nothing")
	samplesFlag := fs.Int("samples", 128, "random playouts per candidate tap")
	budgetFlag := fs.Duration("budget", 8*time.Second, "time limit for planning one tap")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	br := gameBrowser(cfg, *headlessFlag)
	restartHeadedSession(ctx, br)
	d := &kugleDriver{br: br, dataDir: cfg.DataDir, samples: *samplesFlag, budget: *budgetFlag}

	fmt.Println("[1/4] opening Dagens Kuglejagten...")
	openCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	err = openGameWithLogin(openCtx, br, cfg, klublotto.OpenKuglejagten)
	curURL, _ := br.URL(openCtx)
	cancel()
	if err != nil {
		return err
	}
	fmt.Println("       at:", curURL)

	fmt.Println("[2/4] reading the board...")
	live, err := d.readBoard(ctx, 20*time.Second)
	if err != nil {
		return err
	}
	if live.Finished() {
		return fmt.Errorf("%w (the result dialog is up: %q)", klublotto.ErrAlreadyPlayed, live.Result)
	}
	fmt.Printf("       %d×%d board · score %d · target %d · %d taps\n", live.Board.Cols, live.Board.Rows, live.Score, live.Target, live.TapsLeft)
	fmt.Print(indent(live.Board.String(), "       "))
	for _, ch := range live.Challenges {
		fmt.Printf("       challenge: %s%s\n", ch, unknownKind(ch))
	}
	if mm := live.GroupMismatches(); len(mm) > 0 {
		fmt.Printf("       WARNING: our groups differ from the page's at %d cell(s): %v\n", len(mm), mm)
	}

	fmt.Println("[3/4] planning the first tap...")
	plan := d.plan(live, 0)
	printKuglePlan(live.Board, plan, 5)
	if *dryRun {
		fmt.Println("[4/4] dry run — starting nothing.")
		return nil
	}
	if len(plan) == 0 {
		return fmt.Errorf("no group to tap on the opening board")
	}

	fmt.Println("[4/4] starting and playing...")
	if err := d.start(ctx); err != nil {
		return err
	}
	res, err := d.play(ctx)
	if err != nil {
		return err
	}
	return logKuglejagten(ctx, cfg, res)
}

func unknownKind(ch klublotto.KugleChallenge) string {
	if ch.Kind == "" {
		return " — not recognised; the planner ignores it"
	}
	return ""
}

type kugleDriver struct {
	br      *browser.Client
	dataDir string
	samples int
	budget  time.Duration
}

func (d *kugleDriver) read(ctx context.Context) (klublotto.KugleLive, error) {
	c, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return klublotto.ReadKugleLive(c, d.br)
}

// readBoard waits for the game and a full board.
func (d *kugleDriver) readBoard(ctx context.Context, budget time.Duration) (klublotto.KugleLive, error) {
	deadline := time.Now().Add(budget)
	for {
		live, err := d.read(ctx)
		if err == nil && live.Found && (live.Finished() || len(live.Board.Balls) > 0) {
			return live, nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			if err == nil {
				err = errors.New("the game never showed a board")
			}
			return live, fmt.Errorf("kuglejagten: %w", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func (d *kugleDriver) plan(live klublotto.KugleLive, tap int) []klublotto.KugleCandidate {
	return klublotto.KuglePlan(klublotto.KugleState{Board: live.Board, TapsLeft: live.TapsLeft, Challenges: live.Challenges},
		klublotto.KugleOptions{Rules: klublotto.DefaultKugleRules, Samples: d.samples, Seed: int64(tap + 1), Deadline: time.Now().Add(d.budget)})
}

func printKuglePlan(b klublotto.KugleBoard, plan []klublotto.KugleCandidate, n int) {
	for i, c := range plan {
		if i == n {
			break
		}
		fmt.Printf("       %d. %s · expected total %.0f\n", i+1, describeKugleTap(b, c), c.Value())
	}
	if len(plan) == 0 {
		fmt.Println("       (no group of two or more on the board)")
	}
}

func describeKugleTap(b klublotto.KugleBoard, c klublotto.KugleCandidate) string {
	s := fmt.Sprintf("%s %s ×%d (sum %d", c.Group.Tap, c.Group.Color(b), len(c.Group.Cells), c.Group.Sum)
	if c.Group.Golden {
		s += ", gold ×2"
	}
	s += fmt.Sprintf(") +%d", c.Points)
	if c.Bonus > 0 {
		s += fmt.Sprintf(" +%d bonus (%s)", c.Bonus, strings.Join(c.Completes, ", "))
	}
	return s
}

// dismissDialogs closes any dialog but the result: the challenge intro and the
// help dialogs sit over the board and swallow taps.
func (d *kugleDriver) dismissDialogs(ctx context.Context, live klublotto.KugleLive) bool {
	for _, dl := range live.Dialogs {
		if dl == "result" {
			continue
		}
		out, _ := d.br.Eval(ctx, `(() => {
		  const dl = Array.from(document.querySelectorAll('.kl-kuglejagten__dialog')).find(x => !x.classList.contains('kl-kuglejagten__dialog--result'));
		  if (!dl) return 'none';
		  const b = dl.querySelector('.kl-kuglejagten__button--primary') || dl.querySelector('.kl-kuglejagten__dialog-close');
		  if (!b) return 'no button';
		  b.click();
		  return 'closed';
		})()`)
		fmt.Printf("       closed the %q dialog (%s)\n", dl, strings.Trim(strings.TrimSpace(out), `"`))
		return true
	}
	return false
}

// start presses SPIL KUGLEJAGTEN and waits for a board that takes taps.
func (d *kugleDriver) start(ctx context.Context) error {
	deadline := time.Now().Add(45 * time.Second)
	clicks := 0
	for time.Now().Before(deadline) && ctx.Err() == nil {
		live, err := d.read(ctx)
		switch {
		case err != nil || !live.Found:
		case live.Finished():
			return fmt.Errorf("%w (the result dialog is up: %q)", klublotto.ErrAlreadyPlayed, live.Result)
		case d.dismissDialogs(ctx, live):
		case live.Welcome && clicks < 3:
			if p, ok := d.buttonCenter(ctx, ".kl-kuglejagten__welcome-actions .kl-kuglejagten__button--primary"); ok {
				fmt.Println("       pressing SPIL KUGLEJAGTEN")
				_ = d.br.MouseClick(ctx, int(p.X), int(p.Y))
				clicks++
			}
		case !live.Welcome && live.Interactive:
			fmt.Printf("       game on: %d taps, target %d\n", live.TapsLeft, live.Target)
			return nil
		}
		time.Sleep(700 * time.Millisecond)
	}
	return fmt.Errorf("kuglejagten did not start (pressed start %d time(s)) — nothing was tapped; rerun `make kuglejagten`", clicks)
}

// buttonCenter scrolls the element into view and returns its centre.
func (d *kugleDriver) buttonCenter(ctx context.Context, sel string) (klublotto.KuglePoint, bool) {
	sj, _ := json.Marshal(sel)
	out, err := d.br.Eval(ctx, `(() => { const b = document.querySelector(`+string(sj)+`); if (!b) return 'null'; b.scrollIntoView({block: 'center'}); const r = b.getBoundingClientRect(); return JSON.stringify({X: r.x + r.width / 2, Y: r.y + r.height / 2}); })()`)
	var p *klublotto.KuglePoint
	if err != nil || json.Unmarshal([]byte(out), &p) != nil || p == nil {
		return klublotto.KuglePoint{}, false
	}
	return *p, true
}

// waitReady waits until the board takes a tap (two reads agree, so falling
// balls have landed) or the game is over.
func (d *kugleDriver) waitReady(ctx context.Context, budget time.Duration) (klublotto.KugleLive, error) {
	deadline := time.Now().Add(budget)
	var prev string
	var last klublotto.KugleLive
	for {
		live, err := d.read(ctx)
		if err == nil && live.Finished() {
			return live, nil
		}
		if err == nil && live.Found {
			last = live
			if d.dismissDialogs(ctx, live) {
				prev = ""
			} else if live.Interactive {
				key := fmt.Sprintf("%d|%d|%s", live.Score, live.TapsLeft, live.Board)
				if key == prev {
					return live, nil
				}
				prev = key
			}
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			if ctx.Err() != nil {
				return last, ctx.Err()
			}
			return last, fmt.Errorf("the board never settled for a tap (%s)", budget)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// waitTap waits for the page to register a tap: one tap fewer left, or the
// result dialog.
func (d *kugleDriver) waitTap(ctx context.Context, before klublotto.KugleLive, budget time.Duration) bool {
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		// The last tap replaces the whole game with the site's result page, so
		// a finished game counts before the board does.
		if live, err := d.read(ctx); err == nil && (live.Finished() || (live.Found && live.TapsLeft < before.TapsLeft)) {
			return true
		}
		time.Sleep(150 * time.Millisecond)
	}
	return false
}

// tap clicks the group's ball. If the click doesn't register, it falls back to
// the game's keyboard control: focus the ball's button and press Enter.
func (d *kugleDriver) tap(ctx context.Context, live klublotto.KugleLive, g klublotto.KugleGroup) error {
	i := g.Tap.Row*live.Board.Cols + g.Tap.Col
	p := live.Points[i]
	if p == (klublotto.KuglePoint{}) || p.Y < 8 || p.Y > live.Viewport.Y-8 || p.X < 8 || p.X > live.Viewport.X-8 {
		_, _ = d.br.Eval(ctx, `(() => { const s = document.querySelector('.kl-kuglejagten__stage'); if (s) s.scrollIntoView({block: 'center'}); return 1; })()`)
		time.Sleep(500 * time.Millisecond)
		if again, err := d.read(ctx); err == nil && len(again.Points) == len(live.Points) {
			p = again.Points[i]
		}
	}
	if p != (klublotto.KuglePoint{}) {
		d.waitClear(ctx, p, i)
		if err := d.br.MouseClick(ctx, int(p.X+0.5), int(p.Y+0.5)); err == nil && d.waitTap(ctx, live, 3*time.Second) {
			return nil
		}
		fmt.Printf("       the click at (%.0f, %.0f) didn't register — trying the keyboard\n", p.X, p.Y)
	}
	_, _ = d.br.Eval(ctx, fmt.Sprintf(`(() => { const b = document.querySelectorAll('.kl-kuglejagten__cell')[%d]; if (!b) return 'none'; b.focus(); return 'ok'; })()`, i))
	if err := d.br.Press(ctx, "Enter"); err == nil && d.waitTap(ctx, live, 5*time.Second) {
		return nil
	}
	return fmt.Errorf("the board didn't take the tap on %s (score %d, %d taps left)", g.Tap, live.Score, live.TapsLeft)
}

// waitClear waits up to 2s for the point to be clear — the ball's own button or
// the game's canvas topmost at p — and says what covered it if something else
// did. Three of the 40 clicks on 2026-12-02 didn't register (the keyboard
// fallback took them); this names the culprit next time. The canvas counts as
// clear: it's what takes the click (it sat above the buttons on every tap on
// 2026-12-03, and the clicks registered).
func (d *kugleDriver) waitClear(ctx context.Context, p klublotto.KuglePoint, i int) {
	js := fmt.Sprintf(`((x, y, i) => {
	  const b = document.querySelectorAll('.kl-kuglejagten__cell')[i];
	  const e = document.elementFromPoint(x, y);
	  if (!b) return 'no button';
	  if (e === b || b.contains(e)) return 'ok';
	  if (e && e.tagName === 'CANVAS' && e.closest('.kl-kuglejagten')) return 'ok';
	  return e ? e.tagName.toLowerCase() + '.' + String(e.className).trim().split(/\s+/).join('.') : 'nothing';
	})(%f, %f, %d)`, p.X, p.Y, i)
	deadline := time.Now().Add(2 * time.Second)
	for {
		out, _ := d.br.Eval(ctx, js)
		out = strings.Trim(strings.TrimSpace(out), `"`)
		if out == "ok" {
			return
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			fmt.Printf("       (the ball's button is covered by %s)", out)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// kugleResult is what a run achieved.
type kugleResult struct {
	score, target, stars int
	taps                 int
	bestTap              int // the most points one tap scored
	bestSize             int
	challenges           []string // completed challenge IDs, in order
	mismatches           int      // taps whose score or board differed from our prediction
	ended                bool     // the result dialog showed
	resultText           string
}

func (d *kugleDriver) play(ctx context.Context) (kugleResult, error) {
	var res kugleResult
	// One row per tap: what we predicted against what the page scored, with the
	// open cards — the record for explaining a score that differs.
	recPath := filepath.Join(d.dataDir, "kuglejagten-taps.csv")
	rec, err := os.Create(recPath)
	if err != nil {
		return res, err
	}
	defer rec.Close()
	fmt.Fprintln(rec, "tap,cell,color,balls,sum,golden,points,bonus,completes,score_before,score_after,expected_after,taps_left,open_challenges")
	for n := 1; ; n++ {
		live, err := d.waitReady(ctx, 20*time.Second)
		if err != nil {
			return res, err
		}
		res.score, res.target, res.stars = live.Score, live.Target, live.Stars
		if live.Finished() || live.TapsLeft <= 0 {
			break
		}
		if mm := live.GroupMismatches(); len(mm) > 0 {
			fmt.Printf("       WARNING: our groups differ from the page's at %d cell(s): %v\n", len(mm), mm)
		}
		plan := d.plan(live, n)
		if len(plan) == 0 {
			fmt.Println("       no group of two left — the game should end on its own")
			break
		}
		best := plan[0]
		total := live.TapsLeft + n - 1
		fmt.Printf("   [%2d/%d] %s", n, total, describeKugleTap(live.Board, best))
		if err := d.tap(ctx, live, best.Group); err != nil {
			fmt.Println()
			return res, err
		}
		res.taps++
		after, err := d.waitReady(ctx, 20*time.Second)
		if err != nil {
			fmt.Println()
			return res, err
		}
		want := live.Score + best.Points + best.Bonus
		fmt.Printf(" → score %d", after.Score)
		if after.Score != want {
			res.mismatches++
			fmt.Printf(" (expected %d)", want)
		} else if !after.Finished() {
			predicted := live.Board.Remove(best.Group, nil)
			if bad := klublotto.KugleKnownMismatches(predicted, after.Board); bad > 0 {
				res.mismatches++
				fmt.Printf(" (%d fallen ball(s) not where we expected)", bad)
			}
		}
		fmt.Printf(" · %d taps left\n", after.TapsLeft)
		var open []string
		for _, ch := range live.Challenges {
			open = append(open, ch.ID+"="+ch.Kind)
		}
		fmt.Fprintf(rec, "%d,%s,%s,%d,%d,%t,%d,%d,%s,%d,%d,%d,%d,%s\n", n, best.Group.Tap, best.Group.Color(live.Board),
			len(best.Group.Cells), best.Group.Sum, best.Group.Golden, best.Points, best.Bonus,
			strings.Join(best.Completes, " "), live.Score, after.Score, want, after.TapsLeft, strings.Join(open, " "))
		if p := after.Score - live.Score; p > res.bestTap {
			res.bestTap, res.bestSize = p, len(best.Group.Cells)
		}
		res.challenges = append(res.challenges, best.Completes...)
		res.score, res.stars = after.Score, after.Stars
	}
	// The last tap ends the game; its dialog carries the final result.
	final, err := d.waitResult(ctx, 15*time.Second)
	if err == nil && final.Finished() {
		res.score, res.stars = max(res.score, final.Score), max(res.stars, final.Stars)
		if final.Target > 0 {
			res.target = final.Target
		}
		res.ended, res.resultText = true, final.Result
	}
	shot := filepath.Join(d.dataDir, "kuglejagten-result-"+time.Now().UTC().Format("20060102-150405")+".png")
	_ = d.br.Screenshot(ctx, shot)
	fmt.Printf("DONE: score %d of %d · %d taps · result: %q (taps in %s)\n", res.score, res.target, res.taps, res.resultText, recPath)
	return res, nil
}

func (d *kugleDriver) waitResult(ctx context.Context, budget time.Duration) (klublotto.KugleLive, error) {
	deadline := time.Now().Add(budget)
	for {
		live, err := d.read(ctx)
		if err == nil && live.Finished() {
			return live, nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return live, err
		}
		time.Sleep(400 * time.Millisecond)
	}
}

func logKuglejagten(ctx context.Context, cfg *config.Config, res kugleResult) error {
	passed := res.ended && res.target > 0 && res.score >= res.target
	answer := fmt.Sprintf("Score %d / %d", res.score, res.target)
	if res.stars > 0 {
		answer += fmt.Sprintf(" · %d ★", res.stars)
	}
	notes := fmt.Sprintf("%d taps; best tap +%d (%d balls).", res.taps, res.bestTap, res.bestSize)
	if len(res.challenges) > 0 {
		notes += fmt.Sprintf(" Challenges met: %s.", strings.Join(res.challenges, ", "))
	}
	if res.mismatches > 0 {
		notes += fmt.Sprintf(" %d tap(s) scored or fell differently than predicted.", res.mismatches)
	}
	switch {
	case !res.ended:
		notes += " The game's result never showed — check the page."
	case passed:
		notes += fmt.Sprintf(" Target %d reached — daily lod earned.", res.target)
	default:
		notes += fmt.Sprintf(" Missed the %d target.", res.target)
	}
	if res.resultText != "" {
		notes += fmt.Sprintf(" Result: %q.", truncateRunes(res.resultText, 160))
	}
	notes += " Played by the native Go Monte Carlo planner on the visible board (refills sampled; the game's seed is not used)."
	fmt.Printf("       ledger: %s\n", answer)
	return upsertDailyGame(ctx, cfg, "Kuglejagten",
		fmt.Sprintf("Reach %d points in 40 taps (same-colour ball groups)", res.target),
		answer, res.ended, passed, notes)
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
