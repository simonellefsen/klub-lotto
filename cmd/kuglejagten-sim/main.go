// Command kuglejagten-sim plays the Kuglejagten planner over many simulated
// games and prints the score distribution — an offline harness for tuning
// without spending the day's single live game. Boards and refills are drawn at
// random from the game's rules (numbers 1–42, ~6% gold), and challenge cards
// from the pool the game showed on 2026-12-02. Deterministic per --seed, and
// each policy plays the same games, so policies compare paired.
//
//	go run ./cmd/kuglejagten-sim -n 40 -policy greedy,mc
//	go run ./cmd/kuglejagten-sim -n 40 -policy mc -samples 128
package main

import (
	"flag"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"time"

	"github.com/simonellefsen/klub-lotto/internal/klublotto"
)

// pool is the challenge pool as the game's cards word it.
var pool = []struct{ id, label, text string }{
	{"pair", "Fjern to ens tal, der rører hinanden", "+225"},
	{"red7", "Fjern 7 røde kugler på én gang", "+300"},
	{"blue6", "Fjern 6 blå kugler på én gang", "+250"},
	{"col5", "Fjern en lodret række på 5", "+350"},
	{"row5", "Fjern en vandret række på 5", "+350"},
	{"big10", "Fjern 10 kugler i ét træk", "+500"},
	{"sum150", "Fjern kugler med en sum på mindst 150", "+200"},
	{"gold2", "Fjern to gyldne kugler i samme farve i ét træk", "+300"},
	{"goldpair", "Fjern en gylden kugle, der ligger op ad en anden gylden kugle i vilkårlig farve", "+400"},
	{"lucky7", "Fjern en gruppe med lykketallet 7", "+100"},
	{"pts250", "Score mindst 250 point i ét træk", "+250"},
	{"seq3", "Fjern tre tal i rækkefølge i samme farve (fx 21, 22, 23)", "+200"},
}

func main() {
	n := flag.Int("n", 30, "games per policy")
	seed := flag.Int64("seed", 1, "game seed (the same games for every policy)")
	policies := flag.String("policy", "greedy,mc", "comma-separated: greedy, mc")
	samples := flag.Int("samples", 64, "mc: playouts per candidate")
	taps := flag.Int("taps", 40, "taps per game")
	target := flag.Int("target", 4200, "score that wins the day")
	flag.Parse()

	for _, pol := range strings.Split(*policies, ",") {
		pol = strings.TrimSpace(pol)
		start := time.Now()
		var scores []int
		for g := 0; g < *n; g++ {
			scores = append(scores, play(pol, *seed+int64(g), *taps, *samples))
		}
		report(pol, scores, *target, time.Since(start))
	}
}

// play runs one game with the given policy and returns its final score.
func play(policy string, seed int64, taps, samples int) int {
	rules := klublotto.DefaultKugleRules
	world := rand.New(rand.NewSource(seed)) // the game's own draws
	spawn := func() klublotto.KugleBall { return rules.Spawn(world) }
	b := klublotto.NewKugleBoard(8, 10)
	for i := range b.Balls {
		b.Balls[i] = spawn()
	}
	chs := draw(world, nil, 2)
	score := 0
	for t := taps; t > 0; t-- {
		st := klublotto.KugleState{Board: b, TapsLeft: t, Challenges: chs}
		var g klublotto.KugleGroup
		switch policy {
		case "greedy":
			best := -1
			for _, m := range b.Moves(rules.MinGroup) {
				p, bonus, _ := klublotto.KugleImmediate(st, m, rules)
				if p+bonus > best {
					best, g = p+bonus, m
				}
			}
			if best < 0 {
				return score
			}
		case "mc":
			plan := klublotto.KuglePlan(st, klublotto.KugleOptions{Rules: rules, Samples: samples, Seed: seed*1000 + int64(t)})
			if len(plan) == 0 {
				return score
			}
			g = plan[0].Group
		default:
			panic("unknown policy " + policy)
		}
		p, bonus, done := klublotto.KugleImmediate(st, g, rules)
		score += p + bonus
		if len(done) > 0 {
			var keep []klublotto.KugleChallenge
			for _, ch := range chs {
				if !contains(done, ch.ID) {
					keep = append(keep, ch)
				}
			}
			chs = draw(world, keep, 2)
		}
		b = b.Remove(g, spawn)
	}
	return score
}

// draw tops the open cards up to n from the pool, never repeating an open one.
func draw(rng *rand.Rand, open []klublotto.KugleChallenge, n int) []klublotto.KugleChallenge {
	for len(open) < n {
		c := pool[rng.Intn(len(pool))]
		dup := false
		for _, o := range open {
			dup = dup || o.ID == c.id
		}
		if !dup {
			open = append(open, klublotto.ParseKugleChallenge(c.id, c.label, c.text))
		}
	}
	return open
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func report(policy string, scores []int, target int, took time.Duration) {
	sorted := append([]int(nil), scores...)
	sort.Ints(sorted)
	sum, wins := 0, 0
	for _, s := range scores {
		sum += s
		if s >= target {
			wins++
		}
	}
	q := func(p float64) int { return sorted[int(p*float64(len(sorted)-1))] }
	fmt.Printf("%-7s games %d  mean %d  p10 %d  median %d  p90 %d  ≥%d: %d/%d (%.0f%%)  [%s]\n",
		policy, len(scores), sum/len(scores), q(0.1), q(0.5), q(0.9), target, wins, len(scores),
		100*float64(wins)/float64(len(scores)), took.Round(time.Second))
}
