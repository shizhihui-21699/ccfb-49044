package random

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/rand"
)

// Engine generates stratified permuted-block allocations.
//
// Each stratum (center × age band) gets its own deterministic random stream
// derived from the study master seed and the stratum key, so:
//   - allocations are reproducible from the seed;
//   - strata are independent;
//   - within a stratum the two arms never differ by more than half the block
//     size (block sizes 2/4 → absolute imbalance is always ≤ 2).
type Engine struct {
	masterSeed string
	blockSizes []int
}

// NewEngine builds an Engine. blockSizes must be positive even numbers whose
// sum is divisible by the number of groups (two groups here).
func NewEngine(masterSeed string, blockSizes []int) (*Engine, error) {
	if len(blockSizes) == 0 {
		return nil, fmt.Errorf("random: at least one block size is required")
	}
	for _, bs := range blockSizes {
		if bs <= 0 || bs%2 != 0 {
			return nil, fmt.Errorf("random: block size %d must be a positive even integer", bs)
		}
	}
	return &Engine{masterSeed: masterSeed, blockSizes: blockSizes}, nil
}

// stratumRng returns an independent rng for one stratum.
func (e *Engine) stratumRng(stratumKey string) *rand.Rand {
	sum := sha256.Sum256([]byte(e.masterSeed + "::" + stratumKey))
	seed := int64(binary.BigEndian.Uint64(sum[:8]))
	return rand.New(rand.NewSource(seed))
}

// AllocationAt returns the group code assigned to the n-th (0-based) subject
// in the given stratum, plus the block sequence number and position inside the
// block. Group codes alternate A/B by convention; both appear equally in each
// permuted block.
func (e *Engine) AllocationAt(stratumKey string, n int) (group string, blockSeq, position int, err error) {
	if n < 0 {
		return "", 0, 0, fmt.Errorf("random: position %d is negative", n)
	}
	rng := e.stratumRng(stratumKey)

	consumed := 0
	blockSeq = 0
	for {
		bs := e.blockSizes[rng.Intn(len(e.blockSizes))]
		if n < consumed+bs {
			position = n - consumed
			group = permutedBlock(rng, bs)[position]
			return group, blockSeq, position, nil
		}
		consumed += bs
		blockSeq++
	}
}

// permutedBlock produces one randomly permuted block with an equal number of
// A and B entries (Fisher–Yates on an initially balanced slice).
func permutedBlock(rng *rand.Rand, size int) []string {
	block := make([]string, 0, size)
	for i := 0; i < size/2; i++ {
		block = append(block, "A")
	}
	for i := 0; i < size/2; i++ {
		block = append(block, "B")
	}
	rng.Shuffle(size, func(i, j int) { block[i], block[j] = block[j], block[i] })
	return block
}

// Preview returns the first limit allocations of a stratum — useful for
// study-setup verification of the randomization list (blinded access only).
func (e *Engine) Preview(stratumKey string, limit int) ([]string, error) {
	out := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		g, _, _, err := e.AllocationAt(stratumKey, i)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, nil
}
