package klublotto

import (
	"math/rand"
	"runtime"
	"sort"
	"sync"
	"time"
)

// KugleRules are the game's rule constants. GoldenChance and the number range
// only drive the planner's random refills; the live game's refills come from
// its hidden seed, which we don't use.
type KugleRules struct {
	MinGroup     int     // smallest removable group
	GoldenMult   float64 // a group with a gold ball scores this many times its sum
	GoldenChance float64 // share of new balls that are gold
	MinNumber    int
	MaxNumber    int
}

// DefaultKugleRules are the rules the game shipped with (2026-12-02).
var DefaultKugleRules = KugleRules{MinGroup: 2, GoldenMult: 2, GoldenChance: 0.06, MinNumber: 1, MaxNumber: 42}

// Spawn draws a random new ball.
func (r KugleRules) Spawn(rng *rand.Rand) KugleBall {
	return KugleBall{
		Number: r.MinNumber + rng.Intn(r.MaxNumber-r.MinNumber+1),
		Golden: rng.Float64() < r.GoldenChance,
	}
}

// KugleState is a position: the board, the taps left and the open challenges.
type KugleState struct {
	Board      KugleBoard
	TapsLeft   int
	Challenges []KugleChallenge
}

// KugleOptions tune the planner.
type KugleOptions struct {
	Rules    KugleRules
	Samples  int       // random futures played out per candidate tap
	Seed     int64     // seeds the random futures, so a plan is reproducible
	Deadline time.Time // stop sampling here (zero = no limit); at least 4 rounds always run
}

// KugleCandidate is one tap the planner considered.
type KugleCandidate struct {
	Group     KugleGroup
	Points    int      // this tap's points
	Bonus     int      // rewards of the challenges this tap completes
	Completes []string // their IDs
	Future    float64  // mean points of the rest of the game over the sampled futures
	Samples   int
}

// Value is the candidate's expected total: this tap plus the rest of the game.
func (c KugleCandidate) Value() float64 { return float64(c.Points+c.Bonus) + c.Future }

// KugleImmediate scores a tap on the current board: its points, plus the
// rewards of the open challenges it meets.
func KugleImmediate(st KugleState, g KugleGroup, rules KugleRules) (points, bonus int, completes []string) {
	points = g.Points(rules.GoldenMult)
	for _, ch := range st.Challenges {
		if ch.Met(st.Board, g, points) {
			bonus += ch.Reward
			completes = append(completes, ch.ID)
		}
	}
	return points, bonus, completes
}

// KuglePlan ranks every tap on the board, best first, by flat Monte Carlo: each
// candidate is played, the board refilled with random balls, and the rest of
// the game played out greedily; a candidate's value is its own score plus the
// mean of those playouts. All candidates see the same random draws, so their
// comparison isn't noise. Challenges count only while they're the open cards:
// the replacement cards are unknown.
func KuglePlan(st KugleState, opt KugleOptions) []KugleCandidate {
	if opt.Rules.MinGroup == 0 {
		opt.Rules = DefaultKugleRules
	}
	if opt.Samples <= 0 {
		opt.Samples = 64
	}
	moves := st.Board.Moves(opt.Rules.MinGroup)
	cands := make([]KugleCandidate, len(moves))
	for i, g := range moves {
		p, b, done := KugleImmediate(st, g, opt.Rules)
		cands[i] = KugleCandidate{Group: g, Points: p, Bonus: b, Completes: done}
	}
	if st.TapsLeft > 1 && len(cands) > 1 {
		kuglePlayouts(st, cands, opt)
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].Value() > cands[j].Value() })
	return cands
}

// kuglePlayouts fills in each candidate's Future, in rounds of one sample per
// candidate so a deadline cuts every candidate at the same sample count.
func kuglePlayouts(st KugleState, cands []KugleCandidate, opt KugleOptions) {
	workers := min(runtime.GOMAXPROCS(0), len(cands))
	totals := make([]float64, len(cands))
	for s := 0; s < opt.Samples; s++ {
		if s >= 4 && !opt.Deadline.IsZero() && time.Now().After(opt.Deadline) {
			break
		}
		seed := opt.Seed*1_000_003 + int64(s)*7919
		var wg sync.WaitGroup
		next := make(chan int, len(cands))
		for i := range cands {
			next <- i
		}
		close(next)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sim := newKugleSim(st.Board.Cols, st.Board.Rows)
				for i := range next {
					rng := rand.New(rand.NewSource(seed))
					open := map[string]bool{}
					for _, id := range cands[i].Completes {
						open[id] = true // already claimed by this tap
					}
					var chs []KugleChallenge
					for _, ch := range st.Challenges {
						if !open[ch.ID] {
							chs = append(chs, ch)
						}
					}
					board := st.Board.Remove(cands[i].Group, func() KugleBall { return opt.Rules.Spawn(rng) })
					totals[i] += float64(sim.greedy(board, st.TapsLeft-1, chs, opt.Rules, rng))
				}
			}()
		}
		wg.Wait()
		for i := range cands {
			cands[i].Samples = s + 1
		}
	}
	for i := range cands {
		if cands[i].Samples > 0 {
			cands[i].Future = totals[i] / float64(cands[i].Samples)
		}
	}
}

// kugleSim is a playout engine with reusable buffers: a playout is ~40 taps,
// each scanning every group on the board, and runs thousands of times a move.
type kugleSim struct {
	seen    []int32
	stamp   int32
	stack   []int
	cells   []int
	best    []int
	covered []bool
}

func newKugleSim(cols, rows int) *kugleSim {
	n := cols * rows
	return &kugleSim{seen: make([]int32, n), covered: make([]bool, n), stack: make([]int, 0, n), cells: make([]int, 0, n), best: make([]int, 0, n)}
}

// group flood-fills from cell i into s.cells (GroupAt's rule) and returns the
// sum and whether a gold ball is in it.
func (s *kugleSim) group(b KugleBoard, i int) (sum int, golden bool) {
	s.stamp++
	s.cells = s.cells[:0]
	s.stack = append(s.stack[:0], i)
	s.seen[i] = s.stamp
	color := b.Balls[i].Color()
	for len(s.stack) > 0 {
		p := s.stack[len(s.stack)-1]
		s.stack = s.stack[:len(s.stack)-1]
		m := b.Balls[p]
		s.cells = append(s.cells, p)
		sum += m.Number
		golden = golden || m.Golden
		same := m.Color() == color
		col, row := p%b.Cols, p/b.Cols
		for _, d := range kugleSteps {
			c, r := col+d[0], row+d[1]
			if c < 0 || r < 0 || c >= b.Cols || r >= b.Rows {
				continue
			}
			q := r*b.Cols + c
			n := b.Balls[q]
			if s.seen[q] == s.stamp || !n.Known() {
				continue
			}
			if (same && n.Color() == color) || (m.Golden && n.Golden) {
				s.seen[q] = s.stamp
				s.stack = append(s.stack, q)
			}
		}
	}
	return sum, golden
}

// greedy plays taps on b, each time removing the group worth the most right
// now (points plus any open challenge it meets), refilling at random, and
// returns the points scored.
func (s *kugleSim) greedy(b KugleBoard, taps int, chs []KugleChallenge, rules KugleRules, rng *rand.Rand) int {
	total := 0
	spawn := func() KugleBall { return rules.Spawn(rng) }
	for ; taps > 0; taps-- {
		for i := range s.covered {
			s.covered[i] = false
		}
		bestVal, bestCh := -1, -1
		for i := range b.Balls {
			if s.covered[i] || !b.Balls[i].Known() {
				continue
			}
			sum, golden := s.group(b, i)
			color := b.Balls[i].Color()
			for _, p := range s.cells {
				if b.Balls[p].Color() == color {
					s.covered[p] = true
				}
			}
			if len(s.cells) < rules.MinGroup {
				continue
			}
			pts := sum
			if golden {
				pts = int(float64(sum)*rules.GoldenMult + 0.5)
			}
			val, chIdx := pts, -1
			if len(chs) > 0 {
				g := s.asGroup(b, sum, golden)
				for k, ch := range chs {
					if ch.Met(b, g, pts) {
						val += ch.Reward
						chIdx = k
					}
				}
			}
			if val > bestVal {
				bestVal, bestCh = val, chIdx
				s.best = append(s.best[:0], s.cells...)
			}
		}
		if bestVal < 0 {
			break // no group left: the game ends early
		}
		total += bestVal
		if bestCh >= 0 {
			// Count each open card once; its replacement is unknown.
			g := s.asGroupFrom(b, s.best)
			pts := g.Points(rules.GoldenMult)
			var rest []KugleChallenge
			for _, ch := range chs {
				if !ch.Met(b, g, pts) {
					rest = append(rest, ch)
				}
			}
			chs = rest
		}
		b = b.Remove(s.asGroupFrom(b, s.best), spawn)
	}
	return total
}

func (s *kugleSim) asGroup(b KugleBoard, sum int, golden bool) KugleGroup {
	g := s.asGroupFrom(b, s.cells)
	g.Sum, g.Golden = sum, golden
	return g
}

func (s *kugleSim) asGroupFrom(b KugleBoard, cells []int) KugleGroup {
	g := KugleGroup{Cells: make([]KuglePos, len(cells))}
	for k, p := range cells {
		g.Cells[k] = KuglePos{Col: p % b.Cols, Row: p / b.Cols}
		g.Sum += b.Balls[p].Number
		g.Golden = g.Golden || b.Balls[p].Golden
	}
	if len(cells) > 0 {
		g.Tap = g.Cells[0]
	}
	return g
}
