package keyhealth

import (
	"sort"
	"sync"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// Config tunes how long a key is held after each kind of failure. A hold starts at
// the Base duration and doubles each time a probe after the hold fails again, up to
// the Max duration. The zero value is not useful: start from DefaultConfig.
type Config struct {
	// RateLimitBase and RateLimitMax bound the hold after a rate limit when the
	// provider gave no Retry-After hint. Rate limits are per (key, model).
	RateLimitBase, RateLimitMax time.Duration
	// CredentialBase and CredentialMax bound the hold after a rejected credential
	// (revoked key, locked account). It covers every model of the key.
	CredentialBase, CredentialMax time.Duration
	// QuotaBase and QuotaMax bound the hold after an exhausted quota or billing
	// block. Waiting does not help, so the holds are long. Covers every model.
	QuotaBase, QuotaMax time.Duration
	// ModelBase and ModelMax bound the hold after "this key cannot reach this model"
	// (no access, retired model, region block). Per (key, model).
	ModelBase, ModelMax time.Duration
	// MaxRetryAfter caps a provider's Retry-After hint so a bogus header cannot
	// park a key for days.
	MaxRetryAfter time.Duration
	// Now returns the current time; tests replace it. Nil means time.Now.
	Now func() time.Time
}

// DefaultConfig returns conservative production defaults.
func DefaultConfig() Config {
	return Config{
		RateLimitBase:  5 * time.Second,
		RateLimitMax:   5 * time.Minute,
		CredentialBase: time.Hour,
		CredentialMax:  24 * time.Hour,
		QuotaBase:      time.Hour,
		QuotaMax:       24 * time.Hour,
		ModelBase:      time.Hour,
		ModelMax:       24 * time.Hour,
		MaxRetryAfter:  10 * time.Minute,
	}
}

// scope identifies what a hold applies to. An empty model means "the whole key".
type scope struct {
	keyID string
	model string
}

// hold is one active or expired-but-remembered hold.
type hold struct {
	until time.Time
	// level counts consecutive failed probes; it drives the exponential back-off and
	// is reset by a success.
	level int
	class schemas.FailureClass
}

// HoldInfo describes a hold for diagnostics (logs, tests, a future status endpoint).
type HoldInfo struct {
	KeyID string
	// Model is empty when the whole key is held.
	Model string
	Class schemas.FailureClass
	Until time.Time
	// Level is how many times in a row a probe after the hold failed.
	Level int
}

// Tracker remembers which API keys are temporarily unusable. It is safe for
// concurrent use by the many request goroutines of the gateway.
type Tracker struct {
	cfg   Config
	mu    sync.Mutex
	holds map[scope]*hold
}

// NewTracker builds a Tracker. Zero durations in cfg fall back to the defaults, so a
// partially filled Config is valid.
func NewTracker(cfg Config) *Tracker {
	def := DefaultConfig()
	pick := func(v, d time.Duration) time.Duration {
		if v <= 0 {
			return d
		}
		return v
	}
	cfg.RateLimitBase = pick(cfg.RateLimitBase, def.RateLimitBase)
	cfg.RateLimitMax = pick(cfg.RateLimitMax, def.RateLimitMax)
	cfg.CredentialBase = pick(cfg.CredentialBase, def.CredentialBase)
	cfg.CredentialMax = pick(cfg.CredentialMax, def.CredentialMax)
	cfg.QuotaBase = pick(cfg.QuotaBase, def.QuotaBase)
	cfg.QuotaMax = pick(cfg.QuotaMax, def.QuotaMax)
	cfg.ModelBase = pick(cfg.ModelBase, def.ModelBase)
	cfg.ModelMax = pick(cfg.ModelMax, def.ModelMax)
	cfg.MaxRetryAfter = pick(cfg.MaxRetryAfter, def.MaxRetryAfter)
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Tracker{cfg: cfg, holds: make(map[scope]*hold)}
}

// durations returns the (base, max) hold durations for a failure class and whether
// the hold covers every model of the key. ok is false for classes that must not
// hold a key (transient errors, the caller's own faults, timeouts, cancellations).
func (t *Tracker) durations(class schemas.FailureClass) (base, max time.Duration, wholeKey, ok bool) {
	switch class {
	case schemas.FailureClassRateLimit:
		return t.cfg.RateLimitBase, t.cfg.RateLimitMax, false, true
	case schemas.FailureClassCredential:
		return t.cfg.CredentialBase, t.cfg.CredentialMax, true, true
	case schemas.FailureClassQuota:
		return t.cfg.QuotaBase, t.cfg.QuotaMax, true, true
	case schemas.FailureClassModelAccess, schemas.FailureClassModelGone, schemas.FailureClassRegionBlocked:
		return t.cfg.ModelBase, t.cfg.ModelMax, false, true
	}
	return 0, 0, false, false
}

// RecordFailure registers a failed attempt of keyID on model.
//
// Only classes that say something about the key are held (see durations). A hold
// escalates (doubles) only when the previous hold has already expired, i.e. when a
// probe failed: several in-flight requests failing together on the same key must
// not multiply the penalty. retryAfter is the provider's Retry-After hint (0 when
// absent); for rate limits it replaces the exponential duration.
func (t *Tracker) RecordFailure(keyID, model string, class schemas.FailureClass, retryAfter time.Duration) {
	base, max, wholeKey, ok := t.durations(class)
	if !ok || keyID == "" {
		return
	}
	sc := scope{keyID: keyID}
	if !wholeKey {
		sc.model = model
	}

	now := t.cfg.Now()
	t.mu.Lock()
	defer t.mu.Unlock()

	h := t.holds[sc]
	level := 0
	if h != nil {
		if now.Before(h.until) {
			return // already held: a concurrent failure, do not escalate
		}
		level = h.level + 1 // the probe after the previous hold failed too
	}

	d := backoff(base, max, level)
	if class == schemas.FailureClassRateLimit && retryAfter > 0 {
		d = retryAfter
		if d > t.cfg.MaxRetryAfter {
			d = t.cfg.MaxRetryAfter
		}
	}
	t.holds[sc] = &hold{until: now.Add(d), level: level, class: class}
}

// backoff returns base * 2^level, capped at max.
func backoff(base, max time.Duration, level int) time.Duration {
	d := base
	for i := 0; i < level && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	return d
}

// RecordSuccess clears the holds of keyID for model: a served request proves the key
// works, so any remembered back-off level is forgotten.
func (t *Tracker) RecordSuccess(keyID, model string) {
	if keyID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.holds, scope{keyID: keyID})
	delete(t.holds, scope{keyID: keyID, model: model})
}

// heldUntil reports when the hold on (keyID, model) ends, considering both the
// whole-key hold and the model-specific one. The zero time means "not held".
// The caller must hold t.mu.
func (t *Tracker) heldUntil(keyID, model string, now time.Time) time.Time {
	var until time.Time
	for _, sc := range [2]scope{{keyID: keyID}, {keyID: keyID, model: model}} {
		if h := t.holds[sc]; h != nil && now.Before(h.until) && h.until.After(until) {
			until = h.until
		}
	}
	return until
}

// IsHeld reports whether keyID is currently unusable for model.
func (t *Tracker) IsHeld(keyID, model string) bool {
	now := t.cfg.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	return !t.heldUntil(keyID, model, now).IsZero()
}

// Snapshot lists the active holds, soonest-expiring first. Expired holds are not
// listed but are remembered (their back-off level drives the next escalation); the
// map is bounded by the number of keys times models, so it needs no pruning.
func (t *Tracker) Snapshot() []HoldInfo {
	now := t.cfg.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]HoldInfo, 0, len(t.holds))
	for sc, h := range t.holds {
		if now.Before(h.until) {
			out = append(out, HoldInfo{KeyID: sc.keyID, Model: sc.model, Class: h.class, Until: h.until, Level: h.level})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Until.Before(out[j].Until) })
	return out
}

// Filter implements schemas.KeyPoolFilter: it removes held keys from the candidates
// of a key draw.
//
// When EVERY candidate is held the request must still go somewhere: returning an
// empty list would fail it with a 503 even though a provider might have recovered.
// The key whose hold ends soonest is therefore let through as a probe. If the probe
// fails the hold escalates; if it succeeds the key is released.
func (t *Tracker) Filter(_ *schemas.BifrostContext, _ schemas.ModelProvider, model string, keys []schemas.Key) ([]schemas.Key, error) {
	if len(keys) == 0 {
		return keys, nil
	}
	now := t.cfg.Now()
	t.mu.Lock()
	defer t.mu.Unlock()

	healthy := make([]schemas.Key, 0, len(keys))
	var soonest schemas.Key
	var soonestUntil time.Time
	for _, k := range keys {
		until := t.heldUntil(k.ID, model, now)
		if until.IsZero() {
			healthy = append(healthy, k)
			continue
		}
		if soonestUntil.IsZero() || until.Before(soonestUntil) {
			soonest, soonestUntil = k, until
		}
	}
	if len(healthy) > 0 {
		return healthy, nil
	}
	return []schemas.Key{soonest}, nil
}
