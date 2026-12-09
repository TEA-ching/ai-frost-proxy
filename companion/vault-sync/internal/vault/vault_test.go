package vault

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// encrypt wraps vault.Encrypt for tests.
func encrypt(t *testing.T, plain, password string) string {
	t.Helper()
	out, err := Encrypt(plain, password)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

const sample = `{"version":1,"providers":{"groq":{"protocol":"openai","endpoint":"https://api.groq.com/openai/v1","keys":[{"key":"gsk_1","owner":"a@example.com","type":"free"}],"models":[{"id":"m1","usage":"chat"}]}}}`

func TestDecryptRoundTrip(t *testing.T) {
	plain, err := Decrypt(encrypt(t, sample, "token-123"), "token-123")
	if err != nil {
		t.Fatal(err)
	}
	if string(plain) != sample {
		t.Fatalf("round trip mismatch: %q", plain)
	}
}

func TestDecryptRejectsAWrongPassword(t *testing.T) {
	if _, err := Decrypt(encrypt(t, sample, "right"), "wrong"); err == nil {
		t.Fatal("a wrong password must be rejected")
	}
}

func TestDecryptRejectsGarbage(t *testing.T) {
	for _, blob := range []string{"", "not base64 !!!", base64.StdEncoding.EncodeToString([]byte("short")),
		base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("x"), 64))} {
		if _, err := Decrypt(blob, "pw"); err == nil {
			t.Fatalf("garbage %q must be rejected", blob)
		}
	}
}

// The fixture was produced by the real `openssl enc -aes-256-cbc -a -pbkdf2 -iter 100000
// -md sha256` (password 0123456789abcdef): this is the interoperability proof, since the
// other tests encrypt with this package's own primitives.
func TestDecryptsARealOpenSSLBlob(t *testing.T) {
	blob, err := os.ReadFile("../../testdata/vault.sample.enc")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("../../testdata/vault.sample.json")
	if err != nil {
		t.Fatal(err)
	}
	plain, err := Decrypt(string(blob), "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bytes.TrimSpace(plain), bytes.TrimSpace(want)) {
		t.Fatal("decrypted content differs from the plaintext fixture")
	}
	cfg, err := Parse(plain)
	if err != nil || len(cfg.Providers) < 5 {
		t.Fatalf("fixture should parse into a realistic vault: %v, %d providers", err, len(cfg.Providers))
	}
}

func TestParse(t *testing.T) {
	cfg, err := Parse([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if p := cfg.Providers["groq"]; p.Protocol != "openai" || len(p.Keys) != 1 || p.Keys[0].Owner != "a@example.com" {
		t.Fatalf("unexpected parse: %+v", p)
	}
	if _, err := Parse([]byte(`{"providers":{}}`)); err == nil {
		t.Fatal("an empty vault must be rejected: syncing it would delete every provider")
	}
	if _, err := Parse([]byte(`nope`)); err == nil {
		t.Fatal("invalid JSON must be rejected")
	}
}

func TestLoadSendsTheTokenAndDecryptsWithIt(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Path != "/ai.json.enc" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(encrypt(t, sample, "tok")))
	}))
	defer srv.Close()

	cfg, err := Load(context.Background(), srv.Client(), srv.URL+"/", "tok")
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer tok" || len(cfg.Providers) != 1 {
		t.Fatalf("auth=%q providers=%d", gotAuth, len(cfg.Providers))
	}
}

func TestFetchReportsHTTPErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) }))
	defer srv.Close()
	if _, err := Fetch(context.Background(), srv.Client(), srv.URL, "t"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected an HTTP 403 error, got %v", err)
	}
}
