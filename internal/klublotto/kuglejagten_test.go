package klublotto

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

type kugleFixture struct {
	Cols, Rows int
	Cells      []string
	Challenges []struct{ ID, Label, Text string }
}

// loadKugleFixture reads the 2026-12-02 board as the page labelled it before
// the game was started (testdata/kuglejagten-2026-12-02.json).
func loadKugleFixture(t *testing.T) (KugleBoard, []int, []KugleChallenge) {
	t.Helper()
	raw, err := os.ReadFile("testdata/kuglejagten-2026-12-02.json")
	if err != nil {
		t.Fatal(err)
	}
	var f kugleFixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	b := NewKugleBoard(f.Cols, f.Rows)
	sizes := make([]int, f.Cols*f.Rows)
	for _, label := range f.Cells {
		pos, ball, group, err := ParseKugleCell(label)
		if err != nil {
			t.Fatal(err)
		}
		b.Balls[b.index(pos.Col, pos.Row)] = ball
		sizes[b.index(pos.Col, pos.Row)] = group
	}
	var chs []KugleChallenge
	for _, c := range f.Challenges {
		chs = append(chs, ParseKugleChallenge(c.ID, c.Label, c.Text))
	}
	return b, sizes, chs
}

func TestParseKugleCell(t *testing.T) {
	pos, ball, group, err := ParseKugleCell("Række 3, kolonne 7. gul kugle, nummer 14. Gylden kugle. Gruppe med 4 kugler.")
	if err != nil {
		t.Fatal(err)
	}
	if pos != (KuglePos{Col: 6, Row: 2}) || ball != (KugleBall{Number: 14, Golden: true}) || group != 4 {
		t.Fatalf("got %v %v %d", pos, ball, group)
	}
	_, _, group, err = ParseKugleCell("Række 1, kolonne 1. rød kugle, nummer 35. Ingen gruppe at fjerne.")
	if err != nil || group != 0 {
		t.Fatalf("lone ball: group %d, err %v", group, err)
	}
	if _, _, _, err := ParseKugleCell("Række 1, kolonne 1. blå kugle, nummer 35."); err == nil {
		t.Fatal("35 labelled blue must be rejected: the colour follows the number")
	}
}

// Every ball's group, as our flood fill finds it, must have the size the game
// itself printed on that ball — this pins our reading of the rules, gold
// links across colours included, to the live game.
func TestKugleGroupsMatchThePage(t *testing.T) {
	b, sizes, _ := loadKugleFixture(t)
	golden := 0
	for r := 0; r < b.Rows; r++ {
		for c := 0; c < b.Cols; c++ {
			if b.At(c, r).Golden {
				golden++
			}
			got := len(b.GroupAt(c, r).Cells)
			if got == 1 {
				got = 0
			}
			if want := sizes[b.index(c, r)]; got != want {
				t.Errorf("r%dc%d %v: group %d, the page says %d", r+1, c+1, b.At(c, r), got, want)
			}
		}
	}
	if golden == 0 {
		t.Fatal("fixture should hold gold balls")
	}
}

func TestKugleGoldLinksAcrossColours(t *testing.T) {
	b := NewKugleBoard(3, 2)
	// G21* R34* R35        a gold green beside a gold red: tapping the red pair
	// B02  B03  W40        takes the gold green along, but not the blues below.
	b.Balls = []KugleBall{{21, true}, {34, true}, {35, false}, {2, false}, {3, false}, {40, false}}
	g := b.GroupAt(2, 0)
	if len(g.Cells) != 3 || g.Sum != 21+34+35 || !g.Golden {
		t.Fatalf("red tap: %+v", g)
	}
	// From the green side only the touching gold red comes along — the plain
	// red behind it doesn't, because red doesn't spread from a green tap.
	if g := b.GroupAt(0, 0); len(g.Cells) != 2 || g.Sum != 21+34 {
		t.Fatalf("green tap: %+v", g)
	}
	if got := g.Points(2); got != 2*(21+34+35) {
		t.Fatalf("points = %d", got)
	}
}

func TestKugleRemoveFallsAndRefills(t *testing.T) {
	b := NewKugleBoard(2, 3)
	// B01 Y11
	// B02 G21
	// R31 G22
	b.Balls = []KugleBall{{1, false}, {11, false}, {2, false}, {21, false}, {31, false}, {22, false}}
	g := b.GroupAt(1, 1) // the two greens
	open := b.Remove(g, nil)
	want := []KugleBall{{1, false}, {}, {2, false}, {}, {31, false}, {11, false}}
	if !reflect.DeepEqual(open.Balls, want) {
		t.Fatalf("without refill:\n%s", open)
	}
	n := 40
	full := b.Remove(g, func() KugleBall { n++; return KugleBall{Number: n} })
	if full.At(1, 0).Number != 41 || full.At(1, 1).Number != 42 || full.At(1, 2).Number != 11 {
		t.Fatalf("with refill:\n%s", full)
	}
	if moves := b.Moves(2); len(moves) != 2 {
		t.Fatalf("moves = %d, want the blue pair and the green pair", len(moves))
	}
}

func TestParseKugleChallenges(t *testing.T) {
	for _, tc := range []struct {
		label, text string
		want        KugleChallenge
	}{
		{"Score mindst 250 point i ét træk", "≥ 250+250", KugleChallenge{Kind: "movePoints", N: 250, Reward: 250}},
		{"Fjern to gyldne kugler i samme farve i ét træk", "2 ×+300", KugleChallenge{Kind: "goldenCount", N: 2, Reward: 300}},
		{"Fjern to ens tal, der rører hinanden", "+225", KugleChallenge{Kind: "pairSameNumber", N: 2, Reward: 225}},
		{"Fjern 7 røde kugler på én gang", "7 ×+300", KugleChallenge{Kind: "colorCount", N: 7, Color: KugleRed, Reward: 300}},
		{"Fjern 6 blå kugler på én gang", "+250", KugleChallenge{Kind: "colorCount", N: 6, Color: KugleBlue, Reward: 250}},
		{"Fjern en lodret række på 5", "+350", KugleChallenge{Kind: "verticalLine", N: 5, Reward: 350}},
		{"Fjern en vandret række på 5", "+350", KugleChallenge{Kind: "horizontalLine", N: 5, Reward: 350}},
		{"Fjern 10 kugler i ét træk", "10+500", KugleChallenge{Kind: "bigGroup", N: 10, Reward: 500}},
		{"Fjern kugler med en sum på mindst 150", "+200", KugleChallenge{Kind: "minSum", N: 150, Reward: 200}},
		{"Fjern en gylden kugle, der ligger op ad en anden gylden kugle i vilkårlig farve", "+400", KugleChallenge{Kind: "goldenPair", N: 2, Reward: 400}},
		{"Fjern en gruppe med lykketallet 7", "7+100", KugleChallenge{Kind: "luckyNumber", N: 7, Reward: 100}},
		{"Fjern tre tal i rækkefølge i samme farve (fx 21, 22, 23)", "+200", KugleChallenge{Kind: "consecutive", N: 3, Reward: 200}},
		{"Noget helt nyt", "+1.000", KugleChallenge{Reward: 1000}},
	} {
		got := ParseKugleChallenge("x", tc.label, tc.text)
		tc.want.ID, tc.want.Label = "x", tc.label
		if got != tc.want {
			t.Errorf("%q:\n got %+v\nwant %+v", tc.label, got, tc.want)
		}
	}
}

func TestKugleChallengesMet(t *testing.T) {
	b := NewKugleBoard(3, 3)
	// G21 G22 G23
	// G21 B05 R33
	// G24 B06 W40
	b.Balls = []KugleBall{{21, true}, {22, false}, {23, true}, {21, false}, {5, false}, {33, false}, {24, false}, {6, false}, {40, false}}
	g := b.GroupAt(0, 0)
	pts := g.Points(2)
	check := func(label, text string, want bool) {
		t.Helper()
		ch := ParseKugleChallenge("x", label, text)
		if got := ch.Met(b, g, pts); got != want {
			t.Errorf("%q met = %v, want %v (group %+v, %d points)", label, got, want, g, pts)
		}
	}
	check("Fjern to ens tal, der rører hinanden", "+225", true) // 21 over 21
	check("Fjern en lodret række på 3", "+350", true)
	check("Fjern en vandret række på 3", "+350", true)
	check("Fjern en vandret række på 4", "+350", false)
	check("Fjern tre tal i rækkefølge i samme farve", "+200", true) // 21 22 23 24
	check("Fjern to gyldne kugler i samme farve i ét træk", "+300", true)
	check("Fjern en gylden kugle, der ligger op ad en anden gylden kugle i vilkårlig farve", "+400", false)
	check("Score mindst 222 point i ét træk", "+250", true) // (21+22+23+21+24)×2 = 222
	check("Score mindst 250 point i ét træk", "+250", false)
	check("Fjern kugler med en sum på mindst 111", "+200", true) // the sum is before doubling
	check("Fjern kugler med en sum på mindst 150", "+200", false)
	check("Fjern 5 kugler i ét træk", "+500", true)
	check("Fjern en gruppe med lykketallet 7", "+100", false)
}

func TestKuglePlanOnTheRealBoard(t *testing.T) {
	b, _, chs := loadKugleFixture(t)
	if chs[0].Kind != "movePoints" || chs[1].Kind != "goldenCount" {
		t.Fatalf("challenges: %+v", chs)
	}
	st := KugleState{Board: b, TapsLeft: 40, Challenges: chs}
	plan := KuglePlan(st, KugleOptions{Samples: 8, Seed: 1})
	if len(plan) != len(b.Moves(2)) || len(plan) == 0 {
		t.Fatalf("plan has %d candidates, board %d moves", len(plan), len(b.Moves(2)))
	}
	for i := 1; i < len(plan); i++ {
		if plan[i].Value() > plan[0].Value() {
			t.Fatalf("plan not sorted: %v > %v", plan[i].Value(), plan[0].Value())
		}
	}
	if plan[0].Samples != 8 || plan[0].Future <= 0 {
		t.Fatalf("best candidate wasn't played out: %+v", plan[0])
	}
	// Same seed, same plan.
	again := KuglePlan(st, KugleOptions{Samples: 8, Seed: 1})
	if again[0].Group.Tap != plan[0].Group.Tap || again[0].Future != plan[0].Future {
		t.Fatal("plan is not reproducible for a fixed seed")
	}
}

func TestParseKugleLive(t *testing.T) {
	raw, err := os.ReadFile("testdata/kuglejagten-2026-12-02.json")
	if err != nil {
		t.Fatal(err)
	}
	var f kugleFixture
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	page := map[string]any{
		"found": true, "stats": map[string]int{"Point": 0, "Mål": 4200, "Træk": 40, "Stjerner": 0},
		"cols": f.Cols, "rows": f.Rows, "gridShown": true, "interactive": true, "vw": 1400, "vh": 900,
		"dialogs": []string{},
	}
	var cells []map[string]any
	for i, l := range f.Cells {
		cells = append(cells, map[string]any{"label": l, "x": float64(100 + i%8*80), "y": float64(200 + i/8*80), "w": 70.0})
	}
	page["cells"] = cells
	var chs []map[string]any
	for _, c := range f.Challenges {
		chs = append(chs, map[string]any{"id": c.ID, "label": c.Label, "text": c.Text, "done": false})
	}
	chs = append(chs, map[string]any{"id": "big10", "label": "Fjern 10 kugler i ét træk", "text": "10+500", "done": true})
	page["challenges"] = chs
	js, _ := json.Marshal(page)

	live, err := parseKugleLive(string(js))
	if err != nil {
		t.Fatal(err)
	}
	if live.Target != 4200 || live.TapsLeft != 40 || !live.Interactive || live.Finished() {
		t.Fatalf("hud: %+v", live)
	}
	if live.Board.At(6, 0) != (KugleBall{Number: 35}) || live.GroupSizes[6] != 5 {
		t.Fatalf("r1c7 = %v group %d, want red 35 in a group of 5", live.Board.At(6, 0), live.GroupSizes[6])
	}
	if p := live.Points[8]; p != (KuglePoint{100, 280}) {
		t.Fatalf("r2c1 click point = %v", p)
	}
	if len(live.Challenges) != 2 {
		t.Fatalf("a finished (done) card must not count as open: %+v", live.Challenges)
	}
	if mm := live.GroupMismatches(); len(mm) != 0 {
		t.Fatalf("group mismatches: %v", mm)
	}
}

// After the last tap the site replaces the whole game with its own result page
// (2026-12-02). That page is the end of the game, with the final score.
func TestParseKugleLiveEndPage(t *testing.T) {
	page := `Du klarede Kuglejagten! Godt klaret! Du fik 8015 point. Kom tilbage i morgen og spil igen. (Du har allerede optjent dagens lod) 8015 x 6 Mål: 4200 · Din rekord: 8015 TILBAGE TIL SPIL & QUIZ`
	js, _ := json.Marshal(map[string]any{"found": false, "page": page})
	live, err := parseKugleLive(string(js))
	if err != nil {
		t.Fatal(err)
	}
	if !live.Finished() || live.Score != 8015 || live.Target != 4200 {
		t.Fatalf("end page: finished=%v score=%d target=%d", live.Finished(), live.Score, live.Target)
	}
	// A page without the game and without a result is not an end.
	js, _ = json.Marshal(map[string]any{"found": false, "page": "Henter spil…"})
	if live, _ := parseKugleLive(string(js)); live.Finished() {
		t.Fatal("a loading page must not read as finished")
	}
}

func TestKugleAlreadyPlayedPage(t *testing.T) {
	msg, ok := alreadyPlayedMessage("Intet nyt her! Du har allerede spillet Kuglejagten i dag – men der kommer en ny runde i morgen. TILBAGE TIL SPIL & QUIZ")
	if !ok || msg != "Du har allerede spillet Kuglejagten i dag" {
		t.Fatalf("got %q, %v", msg, ok)
	}
}
