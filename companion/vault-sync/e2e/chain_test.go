// Package e2e exercises the whole chain on real components: a fake ai-proxy Worker serves
// an encrypted vault, the synchroniser configures a REAL gateway through its management
// API, and requests then flow through the gateway's key rotation to a fake provider.
//
// It needs a gateway binary built from this repository: set FROST_GATEWAY_BIN. Without it
// the test is skipped.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TEA-ching/ai-frost-proxy/companion/vault-sync/internal/bifrostapi"
	"github.com/TEA-ching/ai-frost-proxy/companion/vault-sync/internal/desired"
	"github.com/TEA-ching/ai-frost-proxy/companion/vault-sync/internal/reconcile"
	"github.com/TEA-ching/ai-frost-proxy/companion/vault-sync/internal/vault"
)

const (
	adminUser  = "admin"
	adminPass  = "e2e-admin-password"
	vaultToken = "e2e-vault-token"
)

// fakeProvider is an OpenAI-compatible upstream with one revoked, one rate-limited and one
// healthy key; it counts calls per key.
type fakeProvider struct {
	mu    sync.Mutex
	calls map[string]int
	srv   *httptest.Server
}

func newFakeProvider(t *testing.T) *fakeProvider {
	f := &fakeProvider{calls: map[string]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"test-model","object":"model"}]}`))
			return
		}
		f.mu.Lock()
		f.calls[key]++
		f.mu.Unlock()
		switch key {
		case "key-revoked":
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":{"message":"Incorrect API key provided","type":"invalid_request_error","code":"invalid_api_key"}}`))
		case "key-limited":
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(429)
			_, _ = w.Write([]byte(`{"error":{"message":"Rate limit reached","type":"rate_limit_error","code":"rate_limit_exceeded"}}`))
		default:
			_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","created":1,"model":"test-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`))
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeProvider) wasted() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls["key-revoked"] + f.calls["key-limited"]
}

// fakeWorker serves the encrypted vault like the ai-proxy Worker does.
func fakeWorker(t *testing.T, vaultJSON string) *httptest.Server {
	blob, err := vault.Encrypt(vaultJSON, vaultToken)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ai.json.enc" || r.Header.Get("Authorization") != "Bearer "+vaultToken {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte(blob))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// startGateway runs a real gateway with the management API protected by an admin login
// and a SQLite config store (the API needs a store to persist what it creates).
func startGateway(t *testing.T, bin string) string {
	dir := t.TempDir()
	cfg := map[string]any{
		"client":       map[string]any{"enforce_auth_on_inference": false},
		"governance":   map[string]any{"auth_config": map[string]any{"admin_username": adminUser, "admin_password": adminPass, "is_enabled": true}},
		"config_store": map[string]any{"enabled": true, "type": "sqlite", "config": map[string]any{"path": filepath.Join(dir, "config.db")}},
		"logs_store":   map[string]any{"enabled": false},
	}
	raw, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	port := freePort(t)
	cmd := exec.Command(bin, "-host", "127.0.0.1", "-port", fmt.Sprint(port), "-app-dir", dir, "-log-style", "pretty")
	cmd.Env = append(os.Environ(), "FROST_KEY_HEALTH=true")
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		if t.Failed() {
			s := logs.String()
			t.Logf("gateway logs:\n%s", s[max(0, len(s)-4000):])
		}
	})
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if resp, err := http.Get(base + "/health"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return base
			}
		}
	}
	t.Fatal("gateway did not become healthy")
	return ""
}

func syncVault(t *testing.T, workerURL string, api *bifrostapi.Client) (reconcile.Report, error) {
	v, err := vault.Load(context.Background(), http.DefaultClient, workerURL, vaultToken)
	if err != nil {
		t.Fatal(err)
	}
	opts := desired.DefaultOptions()
	opts.AllowPrivate = map[string]bool{"fake": true} // the fake provider listens on 127.0.0.1
	return reconcile.Run(context.Background(), api, desired.Build(v, opts), reconcile.Options{
		MaxRetries: 3, RetryBackoffInitialMS: 100, RetryBackoffMaxMS: 200, // Bifrost requires an initial backoff of at least 100 ms
	})
}

func chat(t *testing.T, base, system string) int {
	body, _ := json.Marshal(map[string]any{
		"model":    "fake/test-model",
		"messages": []map[string]string{{"role": "system", "content": system}, {"role": "user", "content": "hi"}},
	})
	resp, err := http.Post(base+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode
}

func TestVaultToGatewayChain(t *testing.T) {
	bin := os.Getenv("FROST_GATEWAY_BIN")
	if bin == "" {
		t.Skip("FROST_GATEWAY_BIN is not set: skipping the end-to-end test")
	}
	upstream := newFakeProvider(t)
	vaultJSON := fmt.Sprintf(`{"version":1,"providers":{"fake":{"protocol":"openai","endpoint":"%s/v1","keys":[
		{"key":"key-revoked","owner":"a@example.com","type":"free"},
		{"key":"key-limited","owner":"b@example.com","type":"free"},
		{"key":"key-good","owner":"c@example.com","type":"paid"},
		{"key":"key-expired","owner":"d@example.com","type":"expired"}],
		"models":[{"id":"test-model","usage":"chat"}]}}}`, upstream.srv.URL)
	worker := fakeWorker(t, vaultJSON)
	base := startGateway(t, bin)
	api := bifrostapi.New(base, adminUser, adminPass, http.DefaultClient)

	// 1. The first sync creates the provider and its four keys.
	rep, err := syncVault(t, worker.URL, api)
	if err != nil {
		t.Fatal(err)
	}
	if rep.ProvidersCreated != 1 || rep.KeysCreated != 4 {
		t.Fatalf("first sync: %s", rep)
	}
	keys, err := api.ListKeys(context.Background(), "fake")
	if err != nil || len(keys) != 4 {
		t.Fatalf("gateway keys: %v %v", keys, err)
	}
	disabled := 0
	for _, k := range keys {
		if !k.IsEnabled() {
			disabled++
		}
	}
	if disabled != 1 {
		t.Fatalf("the expired key must be disabled in the gateway, %d disabled", disabled)
	}

	// 2. A second sync has nothing to do.
	if rep, err = syncVault(t, worker.URL, api); err != nil || rep.Changed() {
		t.Fatalf("second sync must be a no-op: %s, %v", rep, err)
	}

	// 3. Requests flow through the synced keys; the companion learns the bad ones.
	const requests = 20
	for i := 0; i < requests; i++ {
		if got := chat(t, base, fmt.Sprintf("You are assistant %d.", i)); got != 200 {
			t.Fatalf("request %d returned %d: the healthy key must serve it", i, got)
		}
	}
	t.Logf("%d requests served; %d wasted upstream calls on bad keys", requests, upstream.wasted())
	if w := upstream.wasted(); w > 4 {
		t.Fatalf("bad keys should be discovered once and then skipped, but %d calls were wasted", w)
	}
}
