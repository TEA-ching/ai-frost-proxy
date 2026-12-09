// Package e2e runs the real gateway binary against a fake LLM provider to measure what
// the companion changes for key rotation.
//
// The test needs a gateway binary built from this repository (see the Makefile / CI):
// set FROST_GATEWAY_BIN to its path. Without it the tests are skipped, so a plain
// `go test ./...` stays fast.
package e2e

import (
	"bytes"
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
)

// fakeProvider is an OpenAI-compatible upstream whose behaviour depends on the API key
// it is called with, and which counts the calls each key received.
type fakeProvider struct {
	mu    sync.Mutex
	calls map[string]int
	// rateLimitedUntil makes "key-limited" answer 429 until that instant.
	rateLimitedUntil time.Time
	srv              *httptest.Server
}

func newFakeProvider(t *testing.T) *fakeProvider {
	f := &fakeProvider{calls: map[string]int{}, rateLimitedUntil: time.Now().Add(time.Hour)}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeProvider) handle(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if strings.HasSuffix(r.URL.Path, "/models") { // model listing at startup: not counted
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"test-model","object":"model"}]}`))
		return
	}
	f.mu.Lock()
	f.calls[key]++
	limited := key == "key-limited" && time.Now().Before(f.rateLimitedUntil)
	f.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	switch {
	case key == "key-revoked":
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"Incorrect API key provided","type":"invalid_request_error","code":"invalid_api_key"}}`))
	case limited:
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"Rate limit reached for requests","type":"rate_limit_error","code":"rate_limit_exceeded"}}`))
	default:
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"test-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`))
	}
}

// wasted returns how many upstream calls went to keys that could not serve them.
func (f *fakeProvider) wasted() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls["key-revoked"] + f.calls["key-limited"]
}

func (f *fakeProvider) served() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls["key-good"]
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// startGateway launches the gateway with a config pointing at the fake provider and
// returns its base URL. extraEnv lets a test toggle the companion.
func startGateway(t *testing.T, bin string, upstream string, keyNames []string, extraEnv ...string) string {
	t.Helper()
	dir := t.TempDir()
	cfg := map[string]any{
		"client":       map[string]any{"enforce_auth_on_inference": false},
		"config_store": map[string]any{"enabled": false},
		"logs_store":   map[string]any{"enabled": false},
		"providers": map[string]any{
			"fake": map[string]any{
				"custom_provider_config": map[string]any{"base_provider_type": "openai"},
				// Realistic retries (a rate limit rotates only within max_retries) with a short
				// backoff so the test stays fast.
				"network_config": map[string]any{"base_url": upstream, "max_retries": 3, "retry_backoff_initial": 10, "retry_backoff_max": 50},
				"keys":           keyList(keyNames),
			},
		},
	}
	raw, _ := json.MarshalIndent(cfg, "", "  ")
	if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	port := freePort(t)
	cmd := exec.Command(bin, "-host", "127.0.0.1", "-port", fmt.Sprint(port), "-app-dir", dir, "-log-style", "pretty")
	cmd.Env = append(os.Environ(), extraEnv...)
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		if t.Failed() {
			t.Logf("gateway logs:\n%s", tail(logs.String(), 6000))
		}
	})

	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if resp, err := http.Get(base + "/health"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return base
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("gateway did not become healthy:\n%s", tail(logs.String(), 6000))
	return ""
}

// keyList builds the provider's key entries; each key's name is its secret value minus
// the "key-" prefix, which is how the fake provider tells them apart.
func keyList(values []string) []map[string]any {
	out := make([]map[string]any, len(values))
	for i, v := range values {
		out[i] = map[string]any{"name": strings.TrimPrefix(v, "key-"), "value": v, "models": []string{"*"}, "weight": 1.0}
	}
	return out
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

// chat sends one chat completion and returns the HTTP status.
func chat(t *testing.T, base, system string) int {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"model": "fake/test-model",
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": "hello"},
		},
	})
	resp, err := http.Post(base+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	payload, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 && !loggedFailure {
		loggedFailure = true
		t.Logf("first non-200 answer: %d %s", resp.StatusCode, tail(string(payload), 400))
	}
	return resp.StatusCode
}

func gatewayBin(t *testing.T) string {
	bin := os.Getenv("FROST_GATEWAY_BIN")
	if bin == "" {
		t.Skip("FROST_GATEWAY_BIN is not set: skipping the end-to-end test")
	}
	return bin
}

// loggedFailure makes chat() report only the first failing answer.
var loggedFailure bool

const requests = 20

// run sends `requests` requests (each with its own prompt) and returns the number of
// wasted upstream calls plus the number of requests the clients saw succeed.
func run(t *testing.T, env ...string) (wasted, ok int) {
	f := newFakeProvider(t)
	base := startGateway(t, gatewayBin(t), f.srv.URL+"/v1", []string{"key-revoked", "key-limited", "key-good"}, env...)
	for i := 0; i < requests; i++ {
		if chat(t, base, fmt.Sprintf("You are assistant number %d.", i)) == 200 {
			ok++
		}
	}
	return f.wasted(), ok
}

func TestCompanionAvoidsRediscoveringBadKeys(t *testing.T) {
	stockWasted, stockOK := run(t, "FROST_KEY_HEALTH=false")
	frostWasted, frostOK := run(t, "FROST_KEY_HEALTH=true")
	t.Logf("stock Bifrost : %d wasted upstream calls over %d requests (%d served)", stockWasted, requests, stockOK)
	t.Logf("with companion: %d wasted upstream calls over %d requests (%d served)", frostWasted, requests, frostOK)

	if stockOK != requests || frostOK != requests {
		t.Fatalf("every request must still be served (the good key exists): stock=%d frost=%d", stockOK, frostOK)
	}
	if frostWasted >= stockWasted {
		t.Fatalf("the companion must waste fewer upstream calls: stock=%d frost=%d", stockWasted, frostWasted)
	}
	// The revoked key is discovered once and the limited key once per Retry-After
	// window; anything above this means holds are not being honoured.
	if frostWasted > 6 {
		t.Fatalf("too many wasted calls with the companion enabled: %d", frostWasted)
	}
}

// keysUsed returns how many distinct keys received at least one call.
func (f *fakeProvider) keysUsed() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c > 0 {
			n++
		}
	}
	return n
}

func (f *fakeProvider) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = map[string]int{}
}

// With several healthy keys, requests sharing a system prompt must keep hitting the same
// key (so the provider's prompt cache is reused), while different prompts still spread.
func TestAffinityPinsAPromptToOneKey(t *testing.T) {
	bin := gatewayBin(t)
	pool := []string{"key-good", "key-good-2", "key-good-3", "key-good-4"}

	for _, tc := range []struct {
		name         string
		env          string
		samePromptOK func(used int) bool
	}{
		{"stock Bifrost", "FROST_KEY_HEALTH=false", func(used int) bool { return used > 1 }},
		{"with companion", "FROST_KEY_HEALTH=true", func(used int) bool { return used == 1 }},
	} {
		f := newFakeProvider(t)
		base := startGateway(t, bin, f.srv.URL+"/v1", pool, tc.env)

		for i := 0; i < 16; i++ {
			if chat(t, base, "You are a careful translator.") != 200 {
				t.Fatalf("%s: request %d failed", tc.name, i)
			}
		}
		same := f.keysUsed()
		t.Logf("%s: 16 requests with the SAME system prompt used %d key(s)", tc.name, same)
		if !tc.samePromptOK(same) {
			t.Fatalf("%s: unexpected number of keys used for one prompt: %d", tc.name, same)
		}

		if tc.env == "FROST_KEY_HEALTH=true" {
			f.reset()
			for i := 0; i < 40; i++ {
				chat(t, base, fmt.Sprintf("You are assistant number %d.", i))
			}
			spread := f.keysUsed()
			t.Logf("%s: 40 requests with DIFFERENT system prompts used %d key(s)", tc.name, spread)
			if spread < 3 {
				t.Fatalf("different prompts must still spread over the pool, used %d of %d", spread, len(pool))
			}
		}
	}
}
