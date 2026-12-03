package klublotto

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/simonellefsen/klub-lotto/internal/browser"
)

// Kuglejagten renders in the parent page (no iframe): a three.js canvas with an
// accessible grid of one button per ball laid over it. Each button's
// aria-label carries the ball ("Række 1, kolonne 7. rød kugle, nummer 35.
// Gruppe med 5 kugler."), so the board is read from the DOM, exactly — even on
// the welcome screen, before the game is started. The grid is hidden while
// balls are falling and shown when the board takes a tap.

// OpenKuglejagten opens the game. A full page load of its URL lands on the
// Spil & Quiz overview (seen 2026-12-02); the overview's own link opens it, so
// that is the fallback.
func OpenKuglejagten(ctx context.Context, br *browser.Client) error {
	if err := openParentGame(ctx, br, KuglejagtenURL); err != nil {
		return err
	}
	if waitKugleRoot(ctx, br, 6*time.Second) {
		return nil // the game, or a page saying it's over (AlreadyPlayed reads that)
	}
	if u, _ := br.URL(ctx); !strings.Contains(u, "spil-og-quiz") {
		if err := openParentGame(ctx, br, SpilOgQuizURL); err != nil {
			return err
		}
	}
	if _, err := br.Eval(ctx, `(() => { const a = document.querySelector('a[href*="kuglejagten"]'); if (!a) return 'none'; a.click(); return 'ok'; })()`); err != nil {
		return err
	}
	if !waitKugleRoot(ctx, br, 15*time.Second) {
		u, _ := br.URL(ctx)
		return fmt.Errorf("kuglejagten did not open (at %s)", u)
	}
	return nil
}

// waitKugleRoot waits for the game, or for one of the pages the site shows in
// its place once the day's game is over: the result page ("Du fik 8015
// point") or "Du har allerede spillet Kuglejagten i dag".
func waitKugleRoot(ctx context.Context, br *browser.Client, budget time.Duration) bool {
	deadline := time.Now().Add(budget)
	for {
		// Eval hands back a JS string as-is but a boolean wrapped in its JSON
		// envelope, so answer in a string.
		out, _ := br.Eval(ctx, `(() => {
		  if (document.querySelector('.kl-kuglejagten')) return 'yes';
		  const t = ((document.querySelector('main') || document.body || {}).innerText || '').toLowerCase();
		  return /du har allerede spillet kuglejagten|du fik [\d.]+ point/.test(t) ? 'yes' : 'no';
		})()`)
		if strings.TrimSpace(out) == "yes" {
			return true
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		time.Sleep(400 * time.Millisecond)
	}
}

// KuglePoint is a viewport point.
type KuglePoint struct{ X, Y float64 }

// KugleLive is what the page shows.
type KugleLive struct {
	Found       bool
	Board       KugleBoard
	GroupSizes  []int        // the page's own group size per cell, row-major (0 = no group)
	Points      []KuglePoint // the centre of each cell's button, row-major; zero while the grid is hidden
	Score       int
	Target      int
	TapsLeft    int
	Stars       int
	Challenges  []KugleChallenge
	Interactive bool     // the board takes taps now (grid shown, canvas interactive)
	Welcome     bool     // the start screen is up
	Dialogs     []string // open dialogs by modifier: "intro", "result", …
	Result      string   // the result text, once the game is over
	Viewport    KuglePoint
}

// Finished reports that the game is over: its result dialog is up, or the site
// has replaced the game with its result page.
func (l KugleLive) Finished() bool { return l.Result != "" }

// The site's own result page, which replaces the whole game after the last tap
// (seen 2026-12-02): "Du klarede Kuglejagten! Godt klaret! Du fik 8015 point.
// … Mål: 4200 · Din rekord: 8015".
var (
	kugleEndScoreRe  = regexp.MustCompile(`(?i)du fik ([\d.]+) point`)
	kugleEndTargetRe = regexp.MustCompile(`(?i)mål:\s*([\d.]+)`)
)

const kugleLiveJS = `(() => {
  const root = document.querySelector('.kl-kuglejagten');
  if (!root) return JSON.stringify({found: false, page: ((document.querySelector('main') || document.body || {}).innerText || '').replace(/\s+/g, ' ').trim().slice(0, 600)});
  const num = s => { const m = String(s || '').replace(/[.\s]/g, '').match(/-?\d+/); return m ? +m[0] : -1; };
  const stats = {};
  root.querySelectorAll('.kl-kuglejagten__stat').forEach(s => {
    const l = s.querySelector('.kl-kuglejagten__stat-label');
    const v = s.querySelector('.kl-kuglejagten__stat-value');
    const key = s.classList.contains('kl-kuglejagten__stat--stars') ? 'Stjerner' : (l ? l.textContent.trim() : '');
    stats[key] = v ? num(v.textContent) : -1;
  });
  const grid = root.querySelector('.kl-kuglejagten__board-controls');
  const cells = Array.from(root.querySelectorAll('.kl-kuglejagten__cell')).map(b => {
    const r = b.getBoundingClientRect();
    return {label: b.getAttribute('aria-label') || '', x: r.x + r.width / 2, y: r.y + r.height / 2, w: r.width};
  });
  const challenges = Array.from(root.querySelectorAll('.kl-kuglejagten__challenge')).map(c => ({
    id: c.dataset.ch || '', label: c.getAttribute('aria-label') || '', text: (c.textContent || '').trim(),
    done: c.classList.contains('kl-kuglejagten__challenge--done'),
  }));
  const dialogs = [];
  root.querySelectorAll('.kl-kuglejagten__dialog').forEach(d => d.classList.forEach(c => {
    const m = c.match(/^kl-kuglejagten__dialog--(.+)$/);
    if (m && m[1] !== 'scrollable') dialogs.push(m[1]);
  }));
  const result = root.querySelector('.kl-kuglejagten__dialog--result');
  const canvas = root.querySelector('canvas');
  return JSON.stringify({
    found: true, stats, cells, challenges, dialogs,
    cols: grid ? +grid.getAttribute('aria-colcount') : 0,
    rows: grid ? +grid.getAttribute('aria-rowcount') : 0,
    gridShown: !!grid && !grid.hidden,
    interactive: !!canvas && canvas.dataset.interactive === 'true',
    welcome: !!root.querySelector('.kl-kuglejagten__welcome'),
    result: result ? result.innerText.replace(/\s+/g, ' ').trim() : '',
    vw: innerWidth, vh: innerHeight,
  });
})()`

type kugleLiveRaw struct {
	Found bool           `json:"found"`
	Stats map[string]int `json:"stats"`
	Cells []struct {
		Label string  `json:"label"`
		X     float64 `json:"x"`
		Y     float64 `json:"y"`
		W     float64 `json:"w"`
	} `json:"cells"`
	Challenges []struct {
		ID    string `json:"id"`
		Label string `json:"label"`
		Text  string `json:"text"`
		Done  bool   `json:"done"`
	} `json:"challenges"`
	Dialogs     []string `json:"dialogs"`
	Cols        int      `json:"cols"`
	Rows        int      `json:"rows"`
	GridShown   bool     `json:"gridShown"`
	Interactive bool     `json:"interactive"`
	Welcome     bool     `json:"welcome"`
	Result      string   `json:"result"`
	Page        string   `json:"page"`
	VW          float64  `json:"vw"`
	VH          float64  `json:"vh"`
}

// ReadKugleLive reads the game from the page.
func ReadKugleLive(ctx context.Context, br *browser.Client) (KugleLive, error) {
	raw, err := br.Eval(ctx, kugleLiveJS)
	if err != nil {
		return KugleLive{}, err
	}
	return parseKugleLive(raw)
}

func parseKugleLive(raw string) (KugleLive, error) {
	var r kugleLiveRaw
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return KugleLive{}, fmt.Errorf("kuglejagten state: %w", err)
	}
	live := KugleLive{
		Found:       r.Found,
		Score:       r.Stats["Point"],
		Target:      r.Stats["Mål"],
		TapsLeft:    r.Stats["Træk"],
		Stars:       r.Stats["Stjerner"],
		Interactive: r.GridShown && r.Interactive,
		Welcome:     r.Welcome,
		Dialogs:     r.Dialogs,
		Result:      r.Result,
		Viewport:    KuglePoint{r.VW, r.VH},
	}
	if !r.Found {
		if m := kugleEndScoreRe.FindStringSubmatch(r.Page); m != nil {
			live.Result = r.Page
			live.Score, _ = kugleNumber(m[1])
			if t := kugleEndTargetRe.FindStringSubmatch(r.Page); t != nil {
				live.Target, _ = kugleNumber(t[1])
			}
		}
		return live, nil
	}
	if r.Cols <= 0 || r.Rows <= 0 || len(r.Cells) != r.Cols*r.Rows {
		return live, fmt.Errorf("kuglejagten board: %d cells for %d×%d", len(r.Cells), r.Cols, r.Rows)
	}
	live.Board = NewKugleBoard(r.Cols, r.Rows)
	live.GroupSizes = make([]int, r.Cols*r.Rows)
	live.Points = make([]KuglePoint, r.Cols*r.Rows)
	for _, c := range r.Cells {
		pos, ball, group, err := ParseKugleCell(c.Label)
		if err != nil {
			return live, err
		}
		if pos.Col < 0 || pos.Row < 0 || pos.Col >= r.Cols || pos.Row >= r.Rows {
			return live, fmt.Errorf("kuglejagten cell %q is off the %d×%d board", c.Label, r.Cols, r.Rows)
		}
		i := live.Board.index(pos.Col, pos.Row)
		live.Board.Balls[i] = ball
		live.GroupSizes[i] = group
		if c.W > 0 {
			live.Points[i] = KuglePoint{c.X, c.Y}
		}
	}
	for i, b := range live.Board.Balls {
		if !b.Known() {
			return live, fmt.Errorf("kuglejagten board: no ball at r%dc%d", i/r.Cols+1, i%r.Cols+1)
		}
	}
	for _, c := range r.Challenges {
		if !c.Done {
			live.Challenges = append(live.Challenges, ParseKugleChallenge(c.ID, c.Label, c.Text))
		}
	}
	return live, nil
}

// GroupMismatches lists the cells whose group, as our rules compute it,
// differs in size from the one the page printed — a sign the game's rules
// changed under us.
func (l KugleLive) GroupMismatches() []string {
	var out []string
	b := l.Board
	for r := 0; r < b.Rows; r++ {
		for c := 0; c < b.Cols; c++ {
			got := len(b.GroupAt(c, r).Cells)
			if got < 2 {
				got = 0
			}
			if want := l.GroupSizes[b.index(c, r)]; got != want {
				out = append(out, fmt.Sprintf("r%dc%d %d≠%d", r+1, c+1, got, want))
			}
		}
	}
	return out
}

// KnownMismatches counts the cells of want (a predicted board, unknown cells
// skipped) that the live board disagrees with.
func KugleKnownMismatches(want, got KugleBoard) int {
	n := 0
	for i, k := range want.Balls {
		if k.Known() && i < len(got.Balls) && got.Balls[i] != k {
			n++
		}
	}
	return n
}
