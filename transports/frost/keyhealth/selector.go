package keyhealth

import (
	"hash/fnv"
	"math"
	"math/rand"
	"sort"

	"github.com/maximhq/bifrost/core/keyselectors"
	"github.com/maximhq/bifrost/core/schemas"
)

// AffinityContextKey is the BifrostContext key under which Plugin stores a request's
// affinity key (a short hash of its cacheable prompt prefix). Selector reads it.
const AffinityContextKey schemas.BifrostContextKey = "ai-frost-affinity-key"

// Selector implements schemas.KeySelector.
//
// LLM providers cache prompt prefixes per API key (or organisation). Bifrost's stock
// selector draws a weighted random key, which scatters identical prefixes over the
// whole pool and keeps cache hit rates low. When the request carries an affinity
// key, Selector instead ranks the candidates with *weighted rendezvous hashing*:
// the same affinity key keeps choosing the same key, and removing a key (held,
// disabled, deleted) only moves the requests that were bound to it.
//
// fanout > 1 spreads a hot prefix over the N best-ranked keys (uniformly at random)
// so a single key does not take all of its traffic; 1 means strict stickiness.
// Without an affinity key the stock weighted-random selector is used.
func (t *Tracker) Selector(fanout int) schemas.KeySelector {
	if fanout < 1 {
		fanout = 1
	}
	return func(ctx *schemas.BifrostContext, keys []schemas.Key, provider schemas.ModelProvider, model string) (schemas.Key, error) {
		affinity, _ := ctx.Value(AffinityContextKey).(string)
		if affinity == "" || len(keys) == 1 {
			return keyselectors.WeightedRandom(ctx, keys, provider, model)
		}
		ranked := rankByAffinity(keys, affinity)
		n := fanout
		if n > len(ranked) {
			n = len(ranked)
		}
		return ranked[rand.Intn(n)], nil
	}
}

// rankByAffinity orders keys by decreasing weighted-rendezvous score for affinity.
//
// Score(key) = -w / ln(h) where h in (0,1) is a hash of (affinity, key ID) and w the
// key's weight: this is the standard weighted form of highest-random-weight hashing,
// where a key with twice the weight wins twice as often. A non-positive or
// non-finite weight counts as 1 when ALL weights are unusable (uniform), otherwise
// as 0 (never preferred, but still ranked last so it can serve as a last resort).
func rankByAffinity(keys []schemas.Key, affinity string) []schemas.Key {
	anyUsable := false
	for _, k := range keys {
		if usableWeight(k.Weight) > 0 {
			anyUsable = true
			break
		}
	}
	type scored struct {
		key   schemas.Key
		score float64
	}
	list := make([]scored, len(keys))
	for i, k := range keys {
		w := usableWeight(k.Weight)
		if !anyUsable {
			w = 1
		}
		list[i] = scored{key: k, score: weightedScore(affinity, k.ID, w)}
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].score > list[j].score })
	out := make([]schemas.Key, len(list))
	for i, s := range list {
		out[i] = s.key
	}
	return out
}

// usableWeight mirrors the stock selector: negative, NaN and infinite weights count
// as zero.
func usableWeight(w float64) float64 {
	if w < 0 || math.IsNaN(w) || math.IsInf(w, 0) {
		return 0
	}
	return w
}

// weightedScore returns the rendezvous score of (affinity, keyID) for weight w.
func weightedScore(affinity, keyID string, w float64) float64 {
	if w <= 0 {
		return 0
	}
	hasher := fnv.New64a()
	_, _ = hasher.Write([]byte(affinity))
	_, _ = hasher.Write([]byte{0}) // separator so ("ab","c") and ("a","bc") differ
	_, _ = hasher.Write([]byte(keyID))
	// Map the 64-bit hash to (0,1): never exactly 0 or 1, so ln(h) is finite and < 0.
	h := (float64(hasher.Sum64()>>11) + 0.5) / float64(uint64(1)<<53)
	return -w / math.Log(h)
}
