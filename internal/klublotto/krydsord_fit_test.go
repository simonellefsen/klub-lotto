package klublotto

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

func loadKrydsordSlots(t *testing.T, path string) []KrydsordSlot {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var slots []KrydsordSlot
	if err := json.Unmarshal(b, &slots); err != nil {
		t.Fatal(err)
	}
	return slots
}

// slotWord reads a slot's letters back out of a grid built by
// BuildKrydsordGridFromSlotAnswers (rows/cols are 1-indexed).
func slotWord(grid []string, slots []KrydsordSlot, id string) string {
	for _, s := range slots {
		if s.ID != id {
			continue
		}
		var w []rune
		for _, c := range s.Cells {
			w = append(w, []rune(grid[c.Row-1])[c.Col-1])
		}
		return string(w)
	}
	return ""
}

// The 2026-11-30 board, rejected by Danske Spil. The dictionary pinned FURE=KEL
// and offered PLADE=LP; the model answered A11=EP and D5=KEE, and dropping every
// clashing dictionary answer let KEE through. The deterministic steps the
// assembler now runs must keep KEL, take LP, and drop only the wrong SÆT=GIB.
func TestKrydsordFitKeepsDictAnswerTheModelIgnored(t *testing.T) {
	slots := loadKrydsordSlots(t, "testdata/krydsord-slots-2026-11-30.json")
	// The model's answers that day (krydsord-assemble-raw.txt).
	answers := map[string]string{
		"A1": "HARMONIKA", "A2": "EKKO", "A3": "OVAL", "A4": "NR", "A5": "RAV", "A6": "OL",
		"A7": "RYK", "A8": "NISSE", "A9": "ILE", "A10": "DCI", "A11": "EP", "A12": "ERGO",
		"A13": "ET", "A14": "OVN", "A15": "OM", "A16": "NØGLE", "A17": "UDE", "A18": "DRÆ",
		"A19": "SKREG", "A20": "ENS", "A21": "TV", "A22": "RA", "A23": "V",
		"D1": "HENRIVENDE", "D2": "AKRYL", "D3": "TØRN", "D4": "RK", "D5": "KEE", "D6": "GÆS",
		"D7": "MOR", "D8": "POL", "D9": "AND", "D10": "VEST", "D11": "NOVICEN", "D12": "KV",
		"D13": "IV", "D14": "SIR", "D15": "UR", "D16": "KAOS", "D17": "GODER", "D18": "ALLE",
		"D19": "OMEGA", "D20": "O",
	}
	// The short single dictionary answers the assembler pinned that day.
	known := map[string]string{
		"A4": "NR", "A5": "RAV", "A6": "OL", "A7": "GIB", "A9": "ILE", "A13": "ET", "A14": "OVN",
		"A15": "OM", "A17": "UDE", "A20": "ENS", "A21": "TV", "D5": "KEL", "D6": "GÆS",
		"D7": "MOR", "D12": "KV", "D13": "IV", "D14": "SIR", "D15": "UR", "D20": "O", "A23": "V",
	}
	cands := map[string][]string{
		"A11": {"LP", "EP"}, "D1": {"HENRIVENDE", "INDTAGENDE", "TILTALENDE", "ELSKVÆRDIG"},
		"D2": {"NYLON"}, "D4": {"KØ", "NÅ", "RK"},
	}
	fixed := map[string]bool{}
	for id, a := range known {
		answers[id] = a // the assembler forces the dictionary answers
		fixed[id] = true
	}

	swaps := KrydsordFitToFixed(slots, answers, fixed, cands)
	if want := []KrydsordSwap{{ID: "A11", From: "EP", To: "LP"}}; !reflect.DeepEqual(swaps, want) {
		t.Fatalf("swaps = %+v, want %+v", swaps, want)
	}

	var dropped []string
	for {
		worst := KrydsordMostContradictedFixed(slots, answers, fixed)
		if len(worst) == 0 {
			break
		}
		for _, id := range worst {
			dropped = append(dropped, id)
			delete(answers, id)
			delete(fixed, id)
		}
		KrydsordFitToFixed(slots, answers, fixed, cands)
	}
	if want := []string{"A7"}; !reflect.DeepEqual(dropped, want) {
		t.Fatalf("dropped %v, want %v — KEL only clashed with the wrong GIB", dropped, want)
	}

	grid, conflicts := BuildKrydsordGridFromSlotAnswers(KrydsordData{CellCountX: 10, CellCountY: 11}, slots, answers)
	if len(conflicts) > 0 {
		t.Fatalf("conflicts: %v", conflicts)
	}
	for id, want := range map[string]string{"D5": "KEL", "A11": "LP", "A7": "RYK", "D8": "POL"} {
		if got := slotWord(grid, slots, id); got != want {
			t.Errorf("%s = %s, want %s", id, got, want)
		}
	}
}

// A candidate that matches the dictionary letter but breaks another crossing is
// not a fix: the answer stays, and the clash goes on to the drop step.
func TestKrydsordFitRejectsCandidateThatBreaksAnotherCrossing(t *testing.T) {
	slots := []KrydsordSlot{
		mkSlot("A1", 0, 0, 2, false),
		mkSlot("D1", 0, 0, 2, true), // dict, shares A1[0]
		mkSlot("D2", 0, 1, 2, true), // shares A1[1]
	}
	answers := map[string]string{"A1": "EP", "D1": "LX", "D2": "PY"}
	swaps := KrydsordFitToFixed(slots, answers, map[string]bool{"D1": true}, map[string][]string{"A1": {"LO"}})
	if len(swaps) != 0 || answers["A1"] != "EP" {
		t.Fatalf("swaps = %+v, A1 = %s — LO breaks D2's P", swaps, answers["A1"])
	}
}

// Two dictionary answers that only clash with each other are equally suspect:
// both are dropped, as before.
func TestKrydsordMostContradictedFixedTie(t *testing.T) {
	slots := []KrydsordSlot{mkSlot("A1", 0, 0, 2, false), mkSlot("D1", 0, 0, 2, true)}
	answers := map[string]string{"A1": "AB", "D1": "XY"}
	got := KrydsordMostContradictedFixed(slots, answers, map[string]bool{"A1": true, "D1": true})
	if want := []string{"A1", "D1"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := KrydsordMostContradictedFixed(slots, answers, map[string]bool{}); got != nil {
		t.Fatalf("no fixed slots: got %v, want nil", got)
	}
}
