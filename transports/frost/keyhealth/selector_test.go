package keyhealth

import (
	"fmt"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

func ctxWithAffinity(a string) *schemas.BifrostContext {
	ctx := bifrostCtx()
	if a != "" {
		ctx.SetValue(AffinityContextKey, a)
	}
	return ctx
}

func TestSelectorIsStickyPerAffinityKey(t *testing.T) {
	sel := NewTracker(DefaultConfig()).Selector(1)
	pool := keys("k1", "k2", "k3", "k4", "k5")
	first, _ := sel(ctxWithAffinity("prefix-A"), pool, "openai", "m")
	for i := 0; i < 50; i++ {
		got, _ := sel(ctxWithAffinity("prefix-A"), pool, "openai", "m")
		if got.ID != first.ID {
			t.Fatalf("the same affinity key must keep choosing %s, got %s", first.ID, got.ID)
		}
	}
}

func TestSelectorSpreadsDifferentPrefixesOverThePool(t *testing.T) {
	sel := NewTracker(DefaultConfig()).Selector(1)
	pool := keys("k1", "k2", "k3", "k4")
	seen := map[string]int{}
	for i := 0; i < 400; i++ {
		k, _ := sel(ctxWithAffinity(fmt.Sprintf("prefix-%d", i)), pool, "openai", "m")
		seen[k.ID]++
	}
	if len(seen) != len(pool) {
		t.Fatalf("every key should receive some prefixes, got %v", seen)
	}
	for id, n := range seen {
		if n < 50 { // expected ~100 each
			t.Fatalf("key %s is under-used (%d/400): %v", id, n, seen)
		}
	}
}

// The defining property of rendezvous hashing: removing a key only moves the
// prefixes that were bound to it; every other prefix keeps its key (and its warm
// provider-side cache).
func TestRemovingAKeyOnlyMovesItsOwnPrefixes(t *testing.T) {
	sel := NewTracker(DefaultConfig()).Selector(1)
	full := keys("k1", "k2", "k3", "k4", "k5")
	without := keys("k1", "k2", "k4", "k5") // k3 held / removed
	moved := 0
	for i := 0; i < 500; i++ {
		a := fmt.Sprintf("prefix-%d", i)
		before, _ := sel(ctxWithAffinity(a), full, "openai", "m")
		after, _ := sel(ctxWithAffinity(a), without, "openai", "m")
		if before.ID != "k3" && after.ID != before.ID {
			t.Fatalf("prefix %s moved from %s to %s although its key was not removed", a, before.ID, after.ID)
		}
		if before.ID == "k3" {
			moved++
		}
	}
	if moved == 0 {
		t.Fatal("test is vacuous: no prefix was bound to the removed key")
	}
}

func TestSelectorHonoursWeights(t *testing.T) {
	sel := NewTracker(DefaultConfig()).Selector(1)
	pool := []schemas.Key{{ID: "heavy", Weight: 3}, {ID: "light", Weight: 1}}
	heavy := 0
	const n = 4000
	for i := 0; i < n; i++ {
		k, _ := sel(ctxWithAffinity(fmt.Sprintf("p-%d", i)), pool, "openai", "m")
		if k.ID == "heavy" {
			heavy++
		}
	}
	// Expected 75%; allow generous statistical tolerance.
	if ratio := float64(heavy) / n; ratio < 0.70 || ratio > 0.80 {
		t.Fatalf("weight 3:1 should give ~75%% to the heavy key, got %.1f%%", ratio*100)
	}
}

func TestZeroWeightKeyIsRankedLast(t *testing.T) {
	sel := NewTracker(DefaultConfig()).Selector(1)
	pool := []schemas.Key{{ID: "zero", Weight: 0}, {ID: "one", Weight: 1}}
	for i := 0; i < 100; i++ {
		k, _ := sel(ctxWithAffinity(fmt.Sprintf("p-%d", i)), pool, "openai", "m")
		if k.ID != "one" {
			t.Fatalf("a zero-weight key must not be preferred, got %s", k.ID)
		}
	}
}

func TestSelectorWithoutAffinityFallsBackToTheStockSelector(t *testing.T) {
	sel := NewTracker(DefaultConfig()).Selector(1)
	pool := keys("k1", "k2", "k3")
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		k, err := sel(ctxWithAffinity(""), pool, "openai", "m")
		if err != nil {
			t.Fatal(err)
		}
		seen[k.ID] = true
	}
	if len(seen) < 2 {
		t.Fatalf("without an affinity key the draw must be random over the pool, only saw %v", seen)
	}
}

func TestFanoutSpreadsOverTheBestRankedKeysOnly(t *testing.T) {
	sel := NewTracker(DefaultConfig()).Selector(2)
	pool := keys("k1", "k2", "k3", "k4", "k5", "k6")
	top2 := map[string]bool{}
	for _, k := range rankByAffinity(pool, "hot-prefix")[:2] {
		top2[k.ID] = true
	}
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		k, _ := sel(ctxWithAffinity("hot-prefix"), pool, "openai", "m")
		if !top2[k.ID] {
			t.Fatalf("fanout 2 must stay within the two best-ranked keys, got %s", k.ID)
		}
		seen[k.ID] = true
	}
	if len(seen) != 2 {
		t.Fatalf("both of the top-2 keys should be used, saw %v", seen)
	}
}
