package keyhealth

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// fakeClock is a manually advanced clock so hold expiry can be tested without sleeping.
type fakeClock struct{ t time.Time }

func newClock() *fakeClock          { return &fakeClock{t: time.Unix(1_800_000_000, 0)} }
func (c *fakeClock) Now() time.Time { return c.t }
func (c *fakeClock) Advance(d time.Duration) {
	c.t = c.t.Add(d)
}

func newTestTracker(c *fakeClock) *Tracker {
	cfg := DefaultConfig()
	cfg.Now = c.Now
	return NewTracker(cfg)
}

func keys(ids ...string) []schemas.Key {
	out := make([]schemas.Key, len(ids))
	for i, id := range ids {
		out[i] = schemas.Key{ID: id, Name: id, Weight: 1}
	}
	return out
}

func ids(ks []schemas.Key) []string {
	out := make([]string, len(ks))
	for i, k := range ks {
		out[i] = k.ID
	}
	return out
}

func bifrostCtx() *schemas.BifrostContext {
	return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
}

func TestRateLimitHoldsOnlyTheRateLimitedModel(t *testing.T) {
	c := newClock()
	tr := newTestTracker(c)
	tr.RecordFailure("k1", "model-a", schemas.FailureClassRateLimit, 0)

	if !tr.IsHeld("k1", "model-a") {
		t.Fatal("k1 should be held for model-a")
	}
	if tr.IsHeld("k1", "model-b") {
		t.Fatal("a rate limit on model-a must not hold model-b")
	}
	if tr.IsHeld("k2", "model-a") {
		t.Fatal("another key must be unaffected")
	}
}

func TestCredentialAndQuotaHoldEveryModel(t *testing.T) {
	for _, class := range []schemas.FailureClass{schemas.FailureClassCredential, schemas.FailureClassQuota} {
		c := newClock()
		tr := newTestTracker(c)
		tr.RecordFailure("k1", "model-a", class, 0)
		if !tr.IsHeld("k1", "model-b") {
			t.Fatalf("%s must hold the whole key, including other models", class)
		}
	}
}

func TestClassesThatSayNothingAboutTheKeyNeverHold(t *testing.T) {
	c := newClock()
	tr := newTestTracker(c)
	for _, class := range []schemas.FailureClass{
		schemas.FailureClassTransient, schemas.FailureClassCallerFault, schemas.FailureClassUnknown,
		schemas.FailureClassTimeout, schemas.FailureClassCancelled,
	} {
		tr.RecordFailure("k1", "m", class, 0)
	}
	if tr.IsHeld("k1", "m") {
		t.Fatal("transient / caller-fault / unknown / timeout / cancelled must not hold a key")
	}
}

func TestHoldExpiresAndEscalatesOnlyAfterAFailedProbe(t *testing.T) {
	c := newClock()
	tr := newTestTracker(c)

	tr.RecordFailure("k1", "m", schemas.FailureClassRateLimit, 0) // 5s
	// A concurrent in-flight failure while already held must not double the penalty.
	tr.RecordFailure("k1", "m", schemas.FailureClassRateLimit, 0)
	c.Advance(6 * time.Second)
	if tr.IsHeld("k1", "m") {
		t.Fatal("the 5s hold should have expired (no escalation from the concurrent failure)")
	}

	tr.RecordFailure("k1", "m", schemas.FailureClassRateLimit, 0) // the probe failed: 10s
	c.Advance(9 * time.Second)
	if !tr.IsHeld("k1", "m") {
		t.Fatal("after a failed probe the hold should have doubled to 10s")
	}
	c.Advance(2 * time.Second)
	if tr.IsHeld("k1", "m") {
		t.Fatal("the 10s hold should be over")
	}
}

func TestBackoffIsCapped(t *testing.T) {
	c := newClock()
	tr := newTestTracker(c)
	for i := 0; i < 30; i++ {
		tr.RecordFailure("k1", "m", schemas.FailureClassRateLimit, 0)
		c.Advance(25 * time.Hour) // always expired before the next probe
	}
	tr.RecordFailure("k1", "m", schemas.FailureClassRateLimit, 0)
	h := tr.Snapshot()
	if len(h) != 1 {
		t.Fatalf("expected one active hold, got %d", len(h))
	}
	if got := h[0].Until.Sub(c.Now()); got > DefaultConfig().RateLimitMax {
		t.Fatalf("hold %v exceeds the configured maximum %v", got, DefaultConfig().RateLimitMax)
	}
}

func TestRetryAfterOverridesBackoffAndIsCapped(t *testing.T) {
	c := newClock()
	tr := newTestTracker(c)
	tr.RecordFailure("k1", "m", schemas.FailureClassRateLimit, 30*time.Second)
	c.Advance(29 * time.Second)
	if !tr.IsHeld("k1", "m") {
		t.Fatal("Retry-After of 30s should hold for 30s")
	}
	c.Advance(2 * time.Second)
	if tr.IsHeld("k1", "m") {
		t.Fatal("hold should end after Retry-After")
	}

	tr.RecordFailure("k2", "m", schemas.FailureClassRateLimit, 48*time.Hour) // absurd hint
	c.Advance(11 * time.Minute)
	if tr.IsHeld("k2", "m") {
		t.Fatal("a bogus Retry-After must be capped at MaxRetryAfter (10 min)")
	}
}

func TestSuccessReleasesAndResetsTheBackoff(t *testing.T) {
	c := newClock()
	tr := newTestTracker(c)
	tr.RecordFailure("k1", "m", schemas.FailureClassRateLimit, 0)
	c.Advance(6 * time.Second)
	tr.RecordFailure("k1", "m", schemas.FailureClassRateLimit, 0) // level 1 (10s)
	tr.RecordSuccess("k1", "m")
	if tr.IsHeld("k1", "m") {
		t.Fatal("a success must release the key")
	}
	tr.RecordFailure("k1", "m", schemas.FailureClassRateLimit, 0)
	c.Advance(6 * time.Second)
	if tr.IsHeld("k1", "m") {
		t.Fatal("after a success the back-off restarts at the base duration (5s)")
	}
}

func TestFilterRemovesHeldKeys(t *testing.T) {
	c := newClock()
	tr := newTestTracker(c)
	tr.RecordFailure("k2", "m", schemas.FailureClassCredential, 0)

	got, err := tr.Filter(bifrostCtx(), "openai", "m", keys("k1", "k2", "k3"))
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(ids(got)) != "[k1 k3]" {
		t.Fatalf("held key not removed: %v", ids(got))
	}
}

func TestFilterLetsTheSoonestToRecoverKeyThroughWhenAllAreHeld(t *testing.T) {
	c := newClock()
	tr := newTestTracker(c)
	tr.RecordFailure("k1", "m", schemas.FailureClassRateLimit, 60*time.Second)
	tr.RecordFailure("k2", "m", schemas.FailureClassRateLimit, 10*time.Second)
	tr.RecordFailure("k3", "m", schemas.FailureClassRateLimit, 30*time.Second)

	got, err := tr.Filter(bifrostCtx(), "openai", "m", keys("k1", "k2", "k3"))
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(ids(got)) != "[k2]" {
		t.Fatalf("expected the soonest-to-recover key as a probe, got %v", ids(got))
	}
}

func TestFilterWithNoKeys(t *testing.T) {
	tr := newTestTracker(newClock())
	got, err := tr.Filter(bifrostCtx(), "openai", "m", nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("expected an empty result, got %v, %v", got, err)
	}
}
