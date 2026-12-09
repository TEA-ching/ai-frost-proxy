package frost

import (
	"testing"
	"time"
)

func lookupFrom(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestDefaults(t *testing.T) {
	s := SettingsFromEnv(lookupFrom(nil))
	if !s.Enabled || !s.Affinity || s.AffinityFanout != 1 {
		t.Fatalf("unexpected defaults: %+v", s)
	}
	if s.Health.RateLimitBase != 5*time.Second {
		t.Fatalf("default rate limit base should be 5s, got %v", s.Health.RateLimitBase)
	}
}

func TestOverrides(t *testing.T) {
	s := SettingsFromEnv(lookupFrom(map[string]string{
		"FROST_KEY_HEALTH":           "false",
		"FROST_AFFINITY":             "0",
		"FROST_AFFINITY_FANOUT":      "3",
		"FROST_HOLD_RATE_LIMIT_BASE": "10s",
		"FROST_HOLD_QUOTA_MAX":       "48h",
	}))
	if s.Enabled || s.Affinity || s.AffinityFanout != 3 {
		t.Fatalf("overrides not applied: %+v", s)
	}
	if s.Health.RateLimitBase != 10*time.Second || s.Health.QuotaMax != 48*time.Hour {
		t.Fatalf("durations not applied: %+v", s.Health)
	}
}

func TestMalformedValuesFallBackToDefaults(t *testing.T) {
	s := SettingsFromEnv(lookupFrom(map[string]string{
		"FROST_KEY_HEALTH":           "maybe",
		"FROST_AFFINITY_FANOUT":      "-4",
		"FROST_HOLD_RATE_LIMIT_BASE": "soon",
		"FROST_HOLD_QUOTA_BASE":      "-1h",
	}))
	if !s.Enabled || s.AffinityFanout != 1 {
		t.Fatalf("malformed values must not change the defaults: %+v", s)
	}
	if s.Health.RateLimitBase != 5*time.Second || s.Health.QuotaBase != time.Hour {
		t.Fatalf("malformed durations must keep the defaults: %+v", s.Health)
	}
}
