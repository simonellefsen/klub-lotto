package klublotto

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Kuglejagten (added to Klub Lotto 2026-12) is a same-colour group game on an
// 8×10 board of numbered lotto balls. Tapping a group of at least two touching
// balls of one colour removes it and scores the sum of its numbers, doubled if
// a gold-ringed ball is in the group. The columns then fall and refill from the
// top. A day's game is 40 taps, won by ending at or above the target score
// (4200 on 2026-12-02). Two challenge cards pay a bonus when a single tap meets
// them, and are then replaced.
//
// The colour is a function of the number, as on lotto balls:
//
//	blue 1–9 · yellow 10–19 · green 20–29 · red 30–36 · white 37–42
//
// Gold balls also link to touching gold balls of other colours: such a gold
// neighbour goes with the group, but its own colour doesn't spread further.
//
// Only what a player sees is modelled. The balls that refill the board come
// from the game's hidden seed; the planner treats them as unknown, or samples
// them at random, and re-reads the board after every tap.

// KugleColor is a ball's colour. KugleNone marks an empty or unknown cell.
type KugleColor int8

const (
	KugleNone KugleColor = iota
	KugleBlue
	KugleYellow
	KugleGreen
	KugleRed
	KugleWhite
)

// KugleColorOf returns the colour of the ball numbered n.
func KugleColorOf(n int) KugleColor {
	switch {
	case n <= 0:
		return KugleNone
	case n < 10:
		return KugleBlue
	case n < 20:
		return KugleYellow
	case n < 30:
		return KugleGreen
	case n < 37:
		return KugleRed
	default:
		return KugleWhite
	}
}

// String is the colour's Danish name as the game's labels write it.
func (c KugleColor) String() string {
	switch c {
	case KugleBlue:
		return "blå"
	case KugleYellow:
		return "gul"
	case KugleGreen:
		return "grøn"
	case KugleRed:
		return "rød"
	case KugleWhite:
		return "hvid"
	}
	return "?"
}

// Letter is a one-letter tag for board printouts.
func (c KugleColor) Letter() byte {
	switch c {
	case KugleBlue:
		return 'B'
	case KugleYellow:
		return 'Y'
	case KugleGreen:
		return 'G'
	case KugleRed:
		return 'R'
	case KugleWhite:
		return 'W'
	}
	return '?'
}

// KugleBall is one ball. Number 0 is an empty or not-yet-known cell, such as
// the refill after a removal in a lookahead.
type KugleBall struct {
	Number int
	Golden bool
}

// Known reports whether the cell holds a ball we can see.
func (b KugleBall) Known() bool { return b.Number > 0 }

// Color is the ball's colour.
func (b KugleBall) Color() KugleColor { return KugleColorOf(b.Number) }

// KuglePos is a cell: Col 0 is the left column, Row 0 the top row.
type KuglePos struct {
	Col, Row int
}

func (p KuglePos) String() string { return fmt.Sprintf("r%dc%d", p.Row+1, p.Col+1) }

// KugleBoard is the grid, row-major with row 0 at the top.
type KugleBoard struct {
	Cols, Rows int
	Balls      []KugleBall
}

// NewKugleBoard returns an empty cols×rows board.
func NewKugleBoard(cols, rows int) KugleBoard {
	return KugleBoard{Cols: cols, Rows: rows, Balls: make([]KugleBall, cols*rows)}
}

func (b KugleBoard) index(col, row int) int { return row*b.Cols + col }

// At returns the ball at (col, row); the zero ball when off the board.
func (b KugleBoard) At(col, row int) KugleBall {
	if col < 0 || row < 0 || col >= b.Cols || row >= b.Rows {
		return KugleBall{}
	}
	return b.Balls[b.index(col, row)]
}

// Clone returns an independent copy.
func (b KugleBoard) Clone() KugleBoard {
	out := b
	out.Balls = append([]KugleBall(nil), b.Balls...)
	return out
}

// String prints the board one row per line, e.g. "G25* R34 …" (* = gold,
// ??? = unknown).
func (b KugleBoard) String() string {
	var sb strings.Builder
	for r := 0; r < b.Rows; r++ {
		for c := 0; c < b.Cols; c++ {
			if c > 0 {
				sb.WriteByte(' ')
			}
			k := b.At(c, r)
			if !k.Known() {
				sb.WriteString("??? ")
				continue
			}
			fmt.Fprintf(&sb, "%c%02d", k.Color().Letter(), k.Number)
			if k.Golden {
				sb.WriteByte('*')
			} else {
				sb.WriteByte(' ')
			}
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}

// KugleGroup is what one tap removes.
type KugleGroup struct {
	Tap    KuglePos
	Cells  []KuglePos // Cells[0] is Tap
	Sum    int        // the numbers added up, before any gold doubling
	Golden bool       // a gold ball is in the group
}

// Color is the tapped ball's colour, which is the group's colour (gold
// neighbours of another colour can ride along).
func (g KugleGroup) Color(b KugleBoard) KugleColor { return b.At(g.Tap.Col, g.Tap.Row).Color() }

// Points is what the tap scores before challenge bonuses.
func (g KugleGroup) Points(goldenMult float64) int {
	if g.Golden {
		return int(math.Round(float64(g.Sum) * goldenMult))
	}
	return g.Sum
}

var kugleSteps = [4][2]int{{1, 0}, {-1, 0}, {0, 1}, {0, -1}}

// GroupAt is the group a tap on (col, row) removes, following the game's
// flood fill: from a ball of the tapped colour, spread to touching balls of
// that colour; from a gold ball, also to touching gold balls of any colour.
// Unknown cells never join. A single ball is a group of one, which the game
// won't remove.
func (b KugleBoard) GroupAt(col, row int) KugleGroup {
	start := b.At(col, row)
	if !start.Known() {
		return KugleGroup{}
	}
	color := start.Color()
	seen := make([]bool, len(b.Balls))
	seen[b.index(col, row)] = true
	stack := []KuglePos{{col, row}}
	g := KugleGroup{Tap: KuglePos{col, row}}
	for len(stack) > 0 {
		p := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		m := b.At(p.Col, p.Row)
		g.Cells = append(g.Cells, p)
		g.Sum += m.Number
		g.Golden = g.Golden || m.Golden
		sameColor := m.Color() == color
		for _, d := range kugleSteps {
			q := KuglePos{p.Col + d[0], p.Row + d[1]}
			n := b.At(q.Col, q.Row)
			if !n.Known() || seen[b.index(q.Col, q.Row)] {
				continue
			}
			if (sameColor && n.Color() == color) || (m.Golden && n.Golden) {
				seen[b.index(q.Col, q.Row)] = true
				stack = append(stack, q)
			}
		}
	}
	return g
}

// Moves returns every distinct group of at least minSize balls a tap can
// remove, in reading order of the tapped ball. Tapping any ball of a
// same-colour cluster removes the same group, so each cluster appears once.
func (b KugleBoard) Moves(minSize int) []KugleGroup {
	covered := make([]bool, len(b.Balls))
	var out []KugleGroup
	for r := 0; r < b.Rows; r++ {
		for c := 0; c < b.Cols; c++ {
			i := b.index(c, r)
			if covered[i] || !b.Balls[i].Known() {
				continue
			}
			g := b.GroupAt(c, r)
			color := b.Balls[i].Color()
			for _, p := range g.Cells {
				if b.At(p.Col, p.Row).Color() == color {
					covered[b.index(p.Col, p.Row)] = true
				}
			}
			if len(g.Cells) >= minSize {
				out = append(out, g)
			}
		}
	}
	return out
}

// Remove takes the group off the board and lets every column fall, as the game
// does. The cells left open at the top of each column are filled by refill,
// column by column from the left and top to bottom; with a nil refill they
// stay unknown.
func (b KugleBoard) Remove(g KugleGroup, refill func() KugleBall) KugleBoard {
	cleared := b.Clone()
	for _, p := range g.Cells {
		cleared.Balls[cleared.index(p.Col, p.Row)] = KugleBall{}
	}
	out := NewKugleBoard(b.Cols, b.Rows)
	for c := 0; c < b.Cols; c++ {
		n := b.Rows - 1
		for r := b.Rows - 1; r >= 0; r-- {
			if k := cleared.At(c, r); k.Known() {
				out.Balls[out.index(c, n)] = k
				n--
			}
		}
		if refill != nil {
			for r := 0; r <= n; r++ {
				out.Balls[out.index(c, r)] = refill()
			}
		}
	}
	return out
}

// KugleChallenge is one challenge card. Kind is the game's own challenge type
// ("movePoints", "goldenCount", …), or "" for a card whose text we don't
// recognise. N is the card's number: count, sum, points or lucky number.
type KugleChallenge struct {
	ID     string // the card's data-ch, e.g. "pts250"
	Label  string
	Kind   string
	N      int
	Color  KugleColor // colorCount only
	Reward int
}

func (ch KugleChallenge) String() string {
	return fmt.Sprintf("%s (+%d)", ch.Label, ch.Reward)
}

var (
	kugleRewardRe = regexp.MustCompile(`\+\s*([\d.]+)`)
	kugleNumWord  = map[string]int{
		"en": 1, "én": 1, "et": 1, "ét": 1, "to": 2, "tre": 3, "fire": 4, "fem": 5,
		"seks": 6, "syv": 7, "otte": 8, "ni": 9, "ti": 10, "elleve": 11, "tolv": 12,
	}
	kugleColorWord = map[string]KugleColor{
		"blå": KugleBlue, "blåe": KugleBlue, "gule": KugleYellow, "gul": KugleYellow,
		"grønne": KugleGreen, "grøn": KugleGreen, "røde": KugleRed, "rød": KugleRed,
		"hvide": KugleWhite, "hvid": KugleWhite,
	}
	kugleChallengeRes = []struct {
		kind string
		re   *regexp.Regexp
	}{
		// Order matters: the gold cards also say "i ét træk".
		{"goldenPair", regexp.MustCompile(`gylden kugle, der ligger op ad`)},
		{"goldenCount", regexp.MustCompile(`fjern (\S+) gyldne kugler`)},
		{"pairSameNumber", regexp.MustCompile(`(\S+) ens tal`)},
		{"colorCount", regexp.MustCompile(`fjern (\S+) (blåe?|gule?|grønne?|røde?|hvide?) kugler`)},
		{"verticalLine", regexp.MustCompile(`lodret række på (\S+)`)},
		{"horizontalLine", regexp.MustCompile(`vandret række på (\S+)`)},
		{"consecutive", regexp.MustCompile(`(\S+) tal i rækkefølge`)},
		{"minSum", regexp.MustCompile(`sum på mindst (\S+)`)},
		{"luckyNumber", regexp.MustCompile(`lykketallet (\S+)`)},
		{"movePoints", regexp.MustCompile(`mindst (\S+) point`)},
		{"bigGroup", regexp.MustCompile(`fjern (\S+) kugler i ét træk`)},
	}
)

func kugleNumber(s string) (int, bool) {
	s = strings.Trim(strings.ToLower(s), ".,:;()")
	if n, ok := kugleNumWord[s]; ok {
		return n, true
	}
	n, err := strconv.Atoi(strings.ReplaceAll(s, ".", ""))
	return n, err == nil
}

// ParseKugleChallenge reads a challenge card from its label (the card's
// aria-label, e.g. "Score mindst 250 point i ét træk") and its visible text,
// which ends in the reward ("≥ 250+250").
func ParseKugleChallenge(id, label, text string) KugleChallenge {
	ch := KugleChallenge{ID: id, Label: strings.Join(strings.Fields(label), " ")}
	if m := kugleRewardRe.FindAllStringSubmatch(text, -1); len(m) > 0 {
		ch.Reward, _ = kugleNumber(m[len(m)-1][1])
	}
	low := strings.ToLower(ch.Label)
	for _, c := range kugleChallengeRes {
		m := c.re.FindStringSubmatch(low)
		if m == nil {
			continue
		}
		ch.Kind = c.kind
		if len(m) > 1 {
			if n, ok := kugleNumber(m[1]); ok {
				ch.N = n
			} else {
				ch.Kind = "" // a number we can't read: don't guess
				continue
			}
		}
		if c.kind == "colorCount" {
			ch.Color = kugleColorWord[m[2]]
		}
		if c.kind == "goldenPair" {
			ch.N = 2
		}
		break
	}
	return ch
}

// Met reports whether removing g from b (the board before the tap) meets the
// challenge; points is the tap's score.
func (ch KugleChallenge) Met(b KugleBoard, g KugleGroup, points int) bool {
	if len(g.Cells) == 0 {
		return false
	}
	switch ch.Kind {
	case "pairSameNumber":
		for i := range g.Cells {
			for j := i + 1; j < len(g.Cells); j++ {
				p, q := g.Cells[i], g.Cells[j]
				if kugleAbs(p.Col-q.Col)+kugleAbs(p.Row-q.Row) == 1 && b.At(p.Col, p.Row).Number == b.At(q.Col, q.Row).Number {
					return true
				}
			}
		}
		return false
	case "colorCount":
		n := 0
		for _, p := range g.Cells {
			if b.At(p.Col, p.Row).Color() == ch.Color {
				n++
			}
		}
		return n >= ch.N
	case "verticalLine":
		return kugleLongestLine(g.Cells, true) >= ch.N
	case "horizontalLine":
		return kugleLongestLine(g.Cells, false) >= ch.N
	case "bigGroup":
		return len(g.Cells) >= ch.N
	case "minSum":
		return g.Sum >= ch.N
	case "goldenCount":
		color := g.Color(b)
		n := 0
		for _, p := range g.Cells {
			if k := b.At(p.Col, p.Row); k.Golden && k.Color() == color {
				n++
			}
		}
		return n >= ch.N
	case "goldenPair":
		for _, p := range g.Cells {
			if !b.At(p.Col, p.Row).Golden {
				continue
			}
			for _, d := range kugleSteps {
				if b.At(p.Col+d[0], p.Row+d[1]).Golden {
					return true
				}
			}
		}
		return false
	case "luckyNumber":
		for _, p := range g.Cells {
			if b.At(p.Col, p.Row).Number == ch.N {
				return true
			}
		}
		return false
	case "movePoints":
		return points >= ch.N
	case "consecutive":
		return kugleLongestRun(b, g) >= ch.N
	}
	return false
}

func kugleAbs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// kugleLongestLine is the longest straight run of group cells down one column
// (vertical) or along one row.
func kugleLongestLine(cells []KuglePos, vertical bool) int {
	lines := map[int][]int{}
	for _, p := range cells {
		if vertical {
			lines[p.Col] = append(lines[p.Col], p.Row)
		} else {
			lines[p.Row] = append(lines[p.Row], p.Col)
		}
	}
	best := 0
	for _, xs := range lines {
		sort.Ints(xs)
		run := 1
		for i := 1; i < len(xs); i++ {
			if xs[i] == xs[i-1]+1 {
				run++
			} else {
				run = 1
			}
			best = max(best, run)
		}
		best = max(best, run)
	}
	return best
}

// kugleLongestRun is the longest run of consecutive numbers of one colour
// among the group's balls (21, 22, 23 is three).
func kugleLongestRun(b KugleBoard, g KugleGroup) int {
	byColor := map[KugleColor]map[int]bool{}
	for _, p := range g.Cells {
		k := b.At(p.Col, p.Row)
		if byColor[k.Color()] == nil {
			byColor[k.Color()] = map[int]bool{}
		}
		byColor[k.Color()][k.Number] = true
	}
	best := 0
	for _, set := range byColor {
		nums := make([]int, 0, len(set))
		for n := range set {
			nums = append(nums, n)
		}
		sort.Ints(nums)
		run := 1
		best = max(best, 1)
		for i := 1; i < len(nums); i++ {
			if nums[i] == nums[i-1]+1 {
				run++
			} else {
				run = 1
			}
			best = max(best, run)
		}
	}
	return best
}

// ParseKugleCell reads one board button's aria-label, e.g.
//
//	"Række 1, kolonne 7. rød kugle, nummer 35. Gylden kugle. Gruppe med 5 kugler."
//
// group is the game's own group size for that ball (0 for "Ingen gruppe at
// fjerne").
func ParseKugleCell(label string) (pos KuglePos, ball KugleBall, group int, err error) {
	m := kugleCellRe.FindStringSubmatch(label)
	if m == nil {
		return pos, ball, 0, fmt.Errorf("unrecognised board cell %q", label)
	}
	row, _ := strconv.Atoi(m[1])
	col, _ := strconv.Atoi(m[2])
	num, _ := strconv.Atoi(m[4])
	pos = KuglePos{Col: col - 1, Row: row - 1}
	ball = KugleBall{Number: num, Golden: strings.Contains(strings.ToLower(label), "gylden kugle")}
	if want := kugleColorWord[strings.ToLower(m[3])]; want != KugleNone && want != ball.Color() {
		return pos, ball, 0, fmt.Errorf("board cell %q: number %d is not %s", label, num, m[3])
	}
	if g := kugleGroupRe.FindStringSubmatch(label); g != nil {
		group, _ = strconv.Atoi(g[1])
	}
	return pos, ball, group, nil
}

var (
	kugleCellRe  = regexp.MustCompile(`Række (\d+), kolonne (\d+)\. (\S+) kugle, nummer (\d+)`)
	kugleGroupRe = regexp.MustCompile(`Gruppe med (\d+) kugler`)
)
