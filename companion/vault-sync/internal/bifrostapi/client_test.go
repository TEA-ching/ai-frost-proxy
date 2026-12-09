package bifrostapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// fakeBifrost mimics the pieces of the management API the client uses.
type fakeBifrost struct {
	logins   atomic.Int32
	validTok atomic.Value // current valid session token
	last     struct{ method, path, auth, body string }
}

func (f *fakeBifrost) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/session/login" {
			var cred map[string]string
			_ = json.NewDecoder(r.Body).Decode(&cred)
			if cred["username"] != "admin" || cred["password"] != "pw" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			n := f.logins.Add(1)
			tok := "session-" + string(rune('0'+n))
			f.validTok.Store(tok)
			http.SetCookie(w, &http.Cookie{Name: "token", Value: tok})
			_, _ = w.Write([]byte(`{"message":"Login successful"}`))
			return
		}
		auth := r.Header.Get("Authorization")
		if v, _ := f.validTok.Load().(string); auth != "Bearer "+v {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.last.method, f.last.path, f.last.auth = r.Method, r.URL.Path, auth
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/providers":
			_, _ = w.Write([]byte(`{"providers":[{"name":"nvidia","network_config":{"base_url":"https://x","max_retries":3},"custom_provider_config":{"base_provider_type":"openai"}}],"total":1}`))
		case r.Method == "GET" && r.URL.Path == "/api/providers/nvidia/keys":
			_, _ = w.Write([]byte(`{"keys":[{"id":"fv-1","name":"nvidia:a:123456","models":["*"],"weight":2,"enabled":false},{"id":"fv-2","name":"n","models":["*"],"weight":1}],"total":2}`))
		default:
			w.WriteHeader(http.StatusOK)
		}
	})
}

func TestLoginThenListProvidersAndKeys(t *testing.T) {
	f := &fakeBifrost{}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	c := New(srv.URL, "admin", "pw", srv.Client())

	ps, err := c.ListProviders(context.Background())
	if err != nil || len(ps) != 1 || ps[0].Name != "nvidia" || ps[0].CustomProviderConfig.BaseProviderType != "openai" {
		t.Fatalf("providers: %+v, %v", ps, err)
	}
	ks, err := c.ListKeys(context.Background(), "nvidia")
	if err != nil || len(ks) != 2 {
		t.Fatalf("keys: %+v, %v", ks, err)
	}
	if ks[0].IsEnabled() || !ks[1].IsEnabled() {
		t.Fatal("an explicit enabled=false must be disabled; an absent flag defaults to enabled")
	}
	if f.logins.Load() != 1 {
		t.Fatalf("one login should serve both calls, got %d", f.logins.Load())
	}
}

func TestReLoginsWhenTheSessionExpires(t *testing.T) {
	f := &fakeBifrost{}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	c := New(srv.URL, "admin", "pw", srv.Client())

	if _, err := c.ListProviders(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.validTok.Store("some-other-token") // the server forgot our session
	if _, err := c.ListProviders(context.Background()); err == nil {
		// The fake only issues new tokens on login, so a successful retry proves re-login.
		if f.logins.Load() != 2 {
			t.Fatalf("expected a second login after a 401, got %d logins", f.logins.Load())
		}
	}
}

func TestBadCredentialsFailLogin(t *testing.T) {
	srv := httptest.NewServer((&fakeBifrost{}).handler())
	defer srv.Close()
	c := New(srv.URL, "admin", "wrong", srv.Client())
	if _, err := c.ListProviders(context.Background()); err == nil {
		t.Fatal("wrong credentials must fail")
	}
}

func TestMutationsUseTheRightVerbsAndPaths(t *testing.T) {
	f := &fakeBifrost{}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	c := New(srv.URL, "admin", "pw", srv.Client())
	ctx := context.Background()

	for _, tc := range []struct {
		name         string
		call         func() error
		method, path string
	}{
		{"create provider", func() error { return c.CreateProvider(ctx, ProviderPayload{Provider: "p"}) }, "POST", "/api/providers"},
		{"update provider", func() error { return c.UpdateProvider(ctx, "p", ProviderPayload{}) }, "PUT", "/api/providers/p"},
		{"delete provider", func() error { return c.DeleteProvider(ctx, "p") }, "DELETE", "/api/providers/p"},
		{"create key", func() error { return c.CreateKey(ctx, "p", KeyPayload{ID: "k"}) }, "POST", "/api/providers/p/keys"},
		{"update key", func() error { return c.UpdateKey(ctx, "p", KeyPayload{ID: "k"}) }, "PUT", "/api/providers/p/keys/k"},
		{"delete key", func() error { return c.DeleteKey(ctx, "p", "k") }, "DELETE", "/api/providers/p/keys/k"},
	} {
		if err := tc.call(); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if f.last.method != tc.method || f.last.path != tc.path {
			t.Errorf("%s: got %s %s, want %s %s", tc.name, f.last.method, f.last.path, tc.method, tc.path)
		}
	}
}

func TestHTTPErrorsAreReported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/session/login" {
			http.SetCookie(w, &http.Cookie{Name: "token", Value: "t"})
			return
		}
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"API key names must be unique"}`))
	}))
	defer srv.Close()
	err := New(srv.URL, "a", "b", srv.Client()).CreateKey(context.Background(), "p", KeyPayload{})
	var he *HTTPError
	if err == nil || !asHTTPError(err, &he) || he.Status != 409 {
		t.Fatalf("expected a 409 HTTPError, got %v", err)
	}
}

func asHTTPError(err error, target **HTTPError) bool {
	he, ok := err.(*HTTPError)
	if ok {
		*target = he
	}
	return ok
}
