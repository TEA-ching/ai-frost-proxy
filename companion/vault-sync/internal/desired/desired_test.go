package desired

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/TEA-ching/ai-frost-proxy/companion/vault-sync/internal/vault"
)

func fixture(t *testing.T) *vault.Config {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/vault.sample.json")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := vault.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func byName(ps []Provider) map[string]Provider {
	m := map[string]Provider{}
	for _, p := range ps {
		m[p.Name] = p
	}
	return m
}

func TestTrimVersion(t *testing.T) {
	for in, want := range map[string]string{
		"https://api.openai.com/v1":                        "https://api.openai.com",
		"https://api.groq.com/openai/v1":                   "https://api.groq.com/openai",
		"https://generativelanguage.googleapis.com/v1beta": "https://generativelanguage.googleapis.com",
		"https://api.cohere.com/v2":                        "https://api.cohere.com",
		"https://openrouter.ai/api/v1/":                    "https://openrouter.ai/api",
		"https://api.elevenlabs.io":                        "https://api.elevenlabs.io",
		"https://host.example/v1/extra":                    "https://host.example/v1/extra", // version not last: untouched
	} {
		if got := TrimVersion(in); got != want {
			t.Errorf("TrimVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNativeAndCustomProviders(t *testing.T) {
	ps := byName(Build(fixture(t), DefaultOptions()))

	for _, native := range []string{"anthropic", "gemini", "groq", "mistral", "openrouter"} {
		p, ok := ps[native]
		if !ok {
			t.Fatalf("provider %s missing", native)
		}
		if p.Custom || p.BaseType != native {
			t.Errorf("%s must be a native provider of its own type, got custom=%v base=%q", native, p.Custom, p.BaseType)
		}
	}
	// Providers Bifrost does not implement become custom OpenAI-compatible providers.
	for _, custom := range []string{"sambanova", "morph"} {
		p, ok := ps[custom]
		if !ok {
			t.Fatalf("provider %s missing", custom)
		}
		if !p.Custom || p.BaseType != "openai" {
			t.Errorf("%s must be a custom openai-compatible provider, got custom=%v base=%q", custom, p.Custom, p.BaseType)
		}
	}
}

func TestEndpointsAreStrippedOfTheirVersion(t *testing.T) {
	ps := byName(Build(fixture(t), DefaultOptions()))
	for name, p := range ps {
		if versionSegment.MatchString(p.BaseURL) || strings.HasSuffix(p.BaseURL, "/") {
			t.Errorf("%s base URL still has a version/slash: %s", name, p.BaseURL)
		}
	}
}

func TestKeysAreStableUniqueAndSecretFree(t *testing.T) {
	a := Build(fixture(t), DefaultOptions())
	b := Build(fixture(t), DefaultOptions())
	names, ids := map[string]bool{}, map[string]bool{}
	for i, p := range a {
		for j, k := range p.Keys {
			if k.ID != b[i].Keys[j].ID {
				t.Fatalf("key IDs must be deterministic")
			}
			if !strings.HasPrefix(k.ID, ManagedPrefix) {
				t.Errorf("key ID %q lacks the managed prefix", k.ID)
			}
			if names[k.Name] || ids[k.ID] {
				t.Errorf("duplicate key name/id: %s / %s", k.Name, k.ID)
			}
			names[k.Name], ids[k.ID] = true, true
			if strings.Contains(k.Name, k.Value) || strings.Contains(k.Name, "@") {
				t.Errorf("key name %q leaks the secret or the owner's domain", k.Name)
			}
		}
	}
	if len(ids) == 0 {
		t.Fatal("the fixture should yield keys")
	}
}

func TestSecretChangeChangesTheKeyID(t *testing.T) {
	if keyID("groq", "secret-1") == keyID("groq", "secret-2") {
		t.Fatal("a different secret must be a different key")
	}
	if keyID("groq", "s") == keyID("openai", "s") {
		t.Fatal("the same secret on two providers must not collide")
	}
}

func TestExpiredAndQuotaExhaustedKeysAreDisabled(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	cfg := &vault.Config{Providers: map[string]vault.Provider{
		"mistral": {Protocol: "mistral", Endpoint: "https://api.mistral.ai/v1", Keys: []vault.Key{
			{Key: "ok-key-111111", Type: "free"},
			{Key: "expired-222222", Type: "expired"},
			{Key: "exhausted-33333", Type: "free", QuotaResetAt: "2026-12-31T00:00:00Z"},
			{Key: "recovered-44444", Type: "free", QuotaResetAt: "2026-11-01T00:00:00Z"},
		}},
	}}
	opts := DefaultOptions()
	opts.Now = func() time.Time { return now }
	enabled := map[string]bool{}
	for _, k := range Build(cfg, opts)[0].Keys {
		enabled[k.Value] = k.Enabled
	}
	want := map[string]bool{"ok-key-111111": true, "expired-222222": false, "exhausted-33333": false, "recovered-44444": true}
	for k, w := range want {
		if enabled[k] != w {
			t.Errorf("key %s enabled=%v, want %v", k, enabled[k], w)
		}
	}
}

func TestWeightsFollowKeyTypes(t *testing.T) {
	cfg := &vault.Config{Providers: map[string]vault.Provider{
		"groq": {Protocol: "openai", Endpoint: "https://api.groq.com/openai/v1", Keys: []vault.Key{
			{Key: "free-key-000001", Type: "free"}, {Key: "paid-key-000002", Type: "paid"}, {Key: "mystery-00003", Type: "weird"},
		}},
	}}
	w := map[string]float64{}
	for _, k := range Build(cfg, DefaultOptions())[0].Keys {
		w[k.Value] = k.Weight
	}
	if w["free-key-000001"] != 1 || w["paid-key-000002"] != 2 || w["mystery-00003"] != 1 {
		t.Fatalf("unexpected weights: %v", w)
	}
}

func TestDuplicatesEmptyKeysAndKeylessProvidersAreDropped(t *testing.T) {
	cfg := &vault.Config{Providers: map[string]vault.Provider{
		"groq":     {Protocol: "openai", Endpoint: "https://api.groq.com/openai/v1", Keys: []vault.Key{{Key: "same-key-000001"}, {Key: "same-key-000001"}, {Key: ""}}},
		"nokeys":   {Protocol: "openai", Endpoint: "https://x.example/v1"},
		"emptyset": {Protocol: "openai", Endpoint: "https://y.example/v1", Keys: []vault.Key{{Key: ""}}},
	}}
	ps := Build(cfg, DefaultOptions())
	if len(ps) != 1 || ps[0].Name != "groq" || len(ps[0].Keys) != 1 {
		t.Fatalf("expected a single provider with a single key, got %+v", ps)
	}
}

func TestRestrictModelsUsesTheVaultCatalogue(t *testing.T) {
	cfg := &vault.Config{Providers: map[string]vault.Provider{
		"groq": {Protocol: "openai", Endpoint: "https://api.groq.com/openai/v1",
			Keys:   []vault.Key{{Key: "k-000001"}},
			Models: []vault.Model{{ID: "m1"}, {ID: "m2"}}},
	}}
	opts := DefaultOptions()
	if got := Build(cfg, opts)[0].Keys[0].Models; len(got) != 1 || got[0] != "*" {
		t.Fatalf("default must allow every model, got %v", got)
	}
	opts.RestrictModels = true
	got, _ := json.Marshal(Build(cfg, opts)[0].Keys[0].Models)
	if string(got) != `["m1","m2"]` {
		t.Fatalf("restricted models wrong: %s", got)
	}
}

func TestAllowPrivateIsPerProvider(t *testing.T) {
	cfg := &vault.Config{Providers: map[string]vault.Provider{
		"ollama": {Protocol: "openai", Endpoint: "http://ollama.ollama.svc:11434/v1", Keys: []vault.Key{{Key: "k-000001"}}},
		"groq":   {Protocol: "openai", Endpoint: "https://api.groq.com/openai/v1", Keys: []vault.Key{{Key: "k-000002"}}},
	}}
	opts := DefaultOptions()
	opts.AllowPrivate = map[string]bool{"ollama": true}
	got := byName(Build(cfg, opts))
	if !got["ollama"].AllowPrivate || got["groq"].AllowPrivate {
		t.Fatalf("private networks must be allowed only where requested: %+v", got)
	}
}
