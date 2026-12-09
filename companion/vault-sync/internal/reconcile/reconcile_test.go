package reconcile

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/TEA-ching/ai-frost-proxy/companion/vault-sync/internal/bifrostapi"
	"github.com/TEA-ching/ai-frost-proxy/companion/vault-sync/internal/desired"
)

// memAPI is an in-memory Bifrost.
type memAPI struct {
	providers map[string]bifrostapi.ProviderInfo
	keys      map[string]map[string]bifrostapi.KeyInfo
	calls     []string
	failKey   string // key ID whose creation fails
}

func newMem() *memAPI {
	return &memAPI{providers: map[string]bifrostapi.ProviderInfo{}, keys: map[string]map[string]bifrostapi.KeyInfo{}}
}

func (m *memAPI) record(s string) { m.calls = append(m.calls, s) }

func (m *memAPI) ListProviders(context.Context) ([]bifrostapi.ProviderInfo, error) {
	var out []bifrostapi.ProviderInfo
	for _, p := range m.providers {
		out = append(out, p)
	}
	return out, nil
}
func (m *memAPI) ListKeys(_ context.Context, p string) ([]bifrostapi.KeyInfo, error) {
	var out []bifrostapi.KeyInfo
	for _, k := range m.keys[p] {
		out = append(out, k)
	}
	return out, nil
}
func (m *memAPI) CreateProvider(_ context.Context, p bifrostapi.ProviderPayload) error {
	m.record("create-provider " + p.Provider)
	m.providers[p.Provider] = bifrostapi.ProviderInfo{Name: p.Provider, NetworkConfig: p.NetworkConfig, CustomProviderConfig: p.CustomProviderConfig,
		ConcurrencyAndBufferSize: &bifrostapi.ConcurrencyAndBufferSize{Concurrency: 1000, BufferSize: 5000}}
	m.keys[p.Provider] = map[string]bifrostapi.KeyInfo{}
	return nil
}
func (m *memAPI) UpdateProvider(_ context.Context, name string, p bifrostapi.ProviderPayload) error {
	m.record("update-provider " + name)
	cur := m.providers[name]
	cur.NetworkConfig, cur.CustomProviderConfig = p.NetworkConfig, p.CustomProviderConfig
	m.providers[name] = cur
	return nil
}
func (m *memAPI) DeleteProvider(_ context.Context, name string) error {
	m.record("delete-provider " + name)
	delete(m.providers, name)
	delete(m.keys, name)
	return nil
}
func (m *memAPI) CreateKey(_ context.Context, p string, k bifrostapi.KeyPayload) error {
	m.record("create-key " + k.ID)
	if k.ID == m.failKey {
		return errors.New("boom")
	}
	en := k.Enabled
	m.keys[p][k.ID] = bifrostapi.KeyInfo{ID: k.ID, Name: k.Name, Models: k.Models, Weight: k.Weight, Enabled: &en}
	return nil
}
func (m *memAPI) UpdateKey(_ context.Context, p string, k bifrostapi.KeyPayload) error {
	m.record("update-key " + k.ID)
	en := k.Enabled
	m.keys[p][k.ID] = bifrostapi.KeyInfo{ID: k.ID, Name: k.Name, Models: k.Models, Weight: k.Weight, Enabled: &en}
	return nil
}
func (m *memAPI) DeleteKey(_ context.Context, p, id string) error {
	m.record("delete-key " + id)
	delete(m.keys[p], id)
	return nil
}

var opts = Options{MaxRetries: 3, RetryBackoffInitialMS: 200, RetryBackoffMaxMS: 5000}

func prov(name string, keys ...desired.Key) desired.Provider {
	return desired.Provider{Name: name, BaseType: "openai", Custom: true, BaseURL: "https://" + name + ".example", Keys: keys}
}

func key(id string, weight float64, enabled bool) desired.Key {
	return desired.Key{ID: desired.ManagedPrefix + id, Name: "n-" + id, Value: "secret-" + id, Models: []string{"*"}, Weight: weight, Enabled: enabled}
}

func TestFirstRunCreatesEverythingAndSecondRunIsANoOp(t *testing.T) {
	api := newMem()
	want := []desired.Provider{prov("a", key("1", 1, true), key("2", 2, true)), prov("b", key("3", 1, true))}

	rep, err := Run(context.Background(), api, want, opts)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ProvidersCreated != 2 || rep.KeysCreated != 3 {
		t.Fatalf("first run: %s", rep)
	}

	api.calls = nil
	rep, err = Run(context.Background(), api, want, opts)
	if err != nil || rep.Changed() || len(api.calls) != 0 {
		t.Fatalf("a second run must change nothing: %s, calls=%v, err=%v", rep, api.calls, err)
	}
}

func TestDriftIsCorrected(t *testing.T) {
	api := newMem()
	first := []desired.Provider{prov("a", key("1", 1, true))}
	if _, err := Run(context.Background(), api, first, opts); err != nil {
		t.Fatal(err)
	}

	second := []desired.Provider{prov("a", key("1", 3, false))} // weight and enabled changed
	second[0].BaseURL = "https://moved.example"
	rep, err := Run(context.Background(), api, second, opts)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ProvidersUpdated != 1 || rep.KeysUpdated != 1 {
		t.Fatalf("expected a provider and a key update, got %s", rep)
	}
	k := api.keys["a"][desired.ManagedPrefix+"1"]
	if k.Weight != 3 || k.IsEnabled() {
		t.Fatalf("key not corrected: %+v", k)
	}
}

func TestRemovedKeysAndProvidersAreDeleted(t *testing.T) {
	api := newMem()
	if _, err := Run(context.Background(), api, []desired.Provider{prov("a", key("1", 1, true), key("2", 1, true)), prov("b", key("3", 1, true))}, opts); err != nil {
		t.Fatal(err)
	}
	rep, err := Run(context.Background(), api, []desired.Provider{prov("a", key("1", 1, true))}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if rep.KeysDeleted != 2 || rep.ProvidersDeleted != 1 { // key 2 of "a", and provider "b" with its key 3
		t.Fatalf("unexpected deletions: %s", rep)
	}
	if _, still := api.providers["b"]; still {
		t.Fatal("provider b should be gone")
	}
}

func TestHandMadeProvidersAndKeysAreNeverTouched(t *testing.T) {
	api := newMem()
	// An in-cluster Ollama added by hand, and a manual key on a managed provider.
	api.providers["ollama"] = bifrostapi.ProviderInfo{Name: "ollama"}
	api.keys["ollama"] = map[string]bifrostapi.KeyInfo{"manual-1": {ID: "manual-1", Name: "ollama-local"}}
	if _, err := Run(context.Background(), api, []desired.Provider{prov("a", key("1", 1, true))}, opts); err != nil {
		t.Fatal(err)
	}
	api.keys["a"]["manual-2"] = bifrostapi.KeyInfo{ID: "manual-2", Name: "by-hand"}

	rep, err := Run(context.Background(), api, []desired.Provider{prov("a", key("1", 1, true))}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Changed() {
		t.Fatalf("hand-made objects must not be touched: %s", rep)
	}
	for _, c := range api.calls {
		if strings.Contains(c, "manual") || strings.Contains(c, "ollama") {
			t.Fatalf("a hand-made object was modified: %s", c)
		}
	}
}

func TestRefusesAnEmptyDesiredSet(t *testing.T) {
	api := newMem()
	api.providers["a"] = bifrostapi.ProviderInfo{Name: "a"}
	if _, err := Run(context.Background(), api, nil, opts); err == nil {
		t.Fatal("an empty desired set must be refused")
	}
	if len(api.calls) != 0 {
		t.Fatalf("nothing may be called, got %v", api.calls)
	}
}

func TestOneFailingKeyDoesNotBlockTheRest(t *testing.T) {
	api := newMem()
	api.failKey = desired.ManagedPrefix + "2"
	rep, err := Run(context.Background(), api, []desired.Provider{prov("a", key("1", 1, true), key("2", 1, true), key("3", 1, true))}, opts)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("the failure must be reported, got %v", err)
	}
	if _, ok := api.keys["a"][desired.ManagedPrefix+"3"]; !ok || rep.KeysCreated != 3 {
		t.Fatalf("keys after the failing one must still be created: %s", rep)
	}
}

func TestDryRunMutatesNothing(t *testing.T) {
	api := newMem()
	o := opts
	o.DryRun = true
	rep, err := Run(context.Background(), api, []desired.Provider{prov("a", key("1", 1, true))}, o)
	if err != nil || rep.ProvidersCreated != 1 || rep.KeysCreated != 1 {
		t.Fatalf("dry run must report the plan: %s, %v", rep, err)
	}
	if len(api.calls) != 0 || len(api.providers) != 0 {
		t.Fatalf("dry run must not call mutating endpoints: %v", api.calls)
	}
}

func TestForceProvidersUpdatesEvenWithoutDrift(t *testing.T) {
	api := newMem()
	want := []desired.Provider{prov("a", key("1", 1, true))}
	if _, err := Run(context.Background(), api, want, opts); err != nil {
		t.Fatal(err)
	}
	o := opts
	o.ForceProviders = true
	rep, err := Run(context.Background(), api, want, o)
	if err != nil || rep.ProvidersUpdated != 1 {
		t.Fatalf("force must update the provider: %s, %v", rep, err)
	}
}
