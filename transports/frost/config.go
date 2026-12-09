// Package frost wires the ai-frost companion features into the Bifrost HTTP gateway.
//
// It is the only code the fork adds to the gateway's startup path (two lines in
// bifrost-http/main.go); everything else lives in subpackages. With the companion
// disabled, the gateway behaves exactly like upstream Bifrost.
package frost

import (
	"strconv"
	"strings"
	"time"

	"github.com/maximhq/bifrost/transports/v2/frost/keyhealth"
)

// Settings is the companion configuration, read from FROST_* environment variables.
type Settings struct {
	// Enabled turns the whole companion on (FROST_KEY_HEALTH, default true).
	Enabled bool
	// Affinity enables prompt-cache key affinity (FROST_AFFINITY, default true).
	Affinity bool
	// AffinityFanout spreads a hot prefix over the N best-ranked keys
	// (FROST_AFFINITY_FANOUT, default 1 = strict stickiness).
	AffinityFanout int
	// Health tunes hold durations (FROST_HOLD_* variables, Go duration syntax).
	Health keyhealth.Config
}

// SettingsFromEnv reads Settings through lookup (os.LookupEnv in production). Unset or
// malformed values fall back to the defaults, so a typo can never stop the gateway
// from starting.
func SettingsFromEnv(lookup func(string) (string, bool)) Settings {
	s := Settings{
		Enabled:        boolEnv(lookup, "FROST_KEY_HEALTH", true),
		Affinity:       boolEnv(lookup, "FROST_AFFINITY", true),
		AffinityFanout: 1,
		Health:         keyhealth.DefaultConfig(),
	}
	if v, ok := lookup("FROST_AFFINITY_FANOUT"); ok {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n >= 1 {
			s.AffinityFanout = n
		}
	}
	durations := []struct {
		name string
		dst  *time.Duration
	}{
		{"FROST_HOLD_RATE_LIMIT_BASE", &s.Health.RateLimitBase},
		{"FROST_HOLD_RATE_LIMIT_MAX", &s.Health.RateLimitMax},
		{"FROST_HOLD_CREDENTIAL_BASE", &s.Health.CredentialBase},
		{"FROST_HOLD_CREDENTIAL_MAX", &s.Health.CredentialMax},
		{"FROST_HOLD_QUOTA_BASE", &s.Health.QuotaBase},
		{"FROST_HOLD_QUOTA_MAX", &s.Health.QuotaMax},
		{"FROST_HOLD_MODEL_BASE", &s.Health.ModelBase},
		{"FROST_HOLD_MODEL_MAX", &s.Health.ModelMax},
		{"FROST_MAX_RETRY_AFTER", &s.Health.MaxRetryAfter},
	}
	for _, d := range durations {
		if v, ok := lookup(d.name); ok {
			if parsed, err := time.ParseDuration(strings.TrimSpace(v)); err == nil && parsed > 0 {
				*d.dst = parsed
			}
		}
	}
	return s
}

// boolEnv parses a boolean variable, returning def when it is unset or malformed.
func boolEnv(lookup func(string) (string, bool), name string, def bool) bool {
	v, ok := lookup(name)
	if !ok {
		return def
	}
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		return def
	}
	return b
}
