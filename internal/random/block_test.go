package random

import "testing"

func TestPermutedBlockBalanceAndDeterminism(t *testing.T) {
	eng, err := NewEngine("master-seed-001", []int{2, 4})
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}

	// Deterministic: same seed + stratum → same sequence.
	first, err := eng.Preview("S01|ADULT", 50)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	eng2, _ := NewEngine("master-seed-001", []int{2, 4})
	second, err := eng2.Preview("S01|ADULT", 50)
	if err != nil {
		t.Fatalf("Preview replay: %v", err)
	}
	for i := range first {
		if first[i] != second[i] {
			t.Fatalf("allocation not deterministic at %d: %s vs %s", i, first[i], second[i])
		}
	}

	// Different strata get independent streams.
	other, _ := eng.Preview("S01|ELDERLY", 50)
	same := true
	for i := range first {
		if first[i] != other[i] {
			same = false
			break
		}
	}
	if same {
		t.Fatal("expected different strata to produce independent streams")
	}

	// Balance invariant: with block sizes 2/4 the arms can never differ by
	// more than 2 at any prefix, and end balanced per block.
	for _, stratum := range []string{"S01|ADULT", "S02|ADULT", "S02|ELDERLY"} {
		seq, _ := eng.Preview(stratum, 200)
		a, b := 0, 0
		for i, g := range seq {
			if g == "A" {
				a++
			} else {
				b++
			}
			d := a - b
			if d < 0 {
				d = -d
			}
			if d > 2 {
				t.Fatalf("stratum %s: imbalance %d at prefix %d exceeds block guarantee", stratum, d, i+1)
			}
		}
		if a != b {
			t.Fatalf("stratum %s: final counts A=%d B=%d not equal", stratum, a, b)
		}
	}
}

func TestRejectsInvalidBlockSizes(t *testing.T) {
	for _, bs := range [][]int{nil, {}, {0}, {3}, {-2}} {
		if _, err := NewEngine("s", bs); err == nil {
			t.Fatalf("expected error for block sizes %v", bs)
		}
	}
}
