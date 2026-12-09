// Package vault downloads and decrypts the ai-proxy "vault": the JSON document listing
// every provider, API key and model, served encrypted by the ai-proxy Worker.
package vault

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// pbkdf2Iterations matches `openssl enc -pbkdf2 -iter 100000`, the format the Worker
// and scripts/shell_vault.sh use.
const pbkdf2Iterations = 100_000

// opensslMagic starts every OpenSSL "salted" container.
var opensslMagic = []byte("Salted__")

// Key is one API key of a provider.
type Key struct {
	Key   string `json:"key"`
	Owner string `json:"owner,omitempty"`
	// Type is the key tier: free, paid, premium, unlimited, or expired.
	Type string `json:"type,omitempty"`
	// QuotaResetAt (RFC 3339) says the key is exhausted until that instant.
	QuotaResetAt string `json:"quotaResetAt,omitempty"`
}

// Model is one model offered by a provider.
type Model struct {
	ID    string `json:"id"`
	Usage string `json:"usage,omitempty"`
}

// Provider is one upstream LLM provider.
type Provider struct {
	// Protocol is the wire protocol: openai, anthropic, gemini, mistral, cohere, ...
	Protocol  string  `json:"protocol"`
	Endpoint  string  `json:"endpoint"`
	UserAgent string  `json:"userAgent,omitempty"`
	Keys      []Key   `json:"keys"`
	Models    []Model `json:"models"`
}

// Config is the decrypted vault. Fields the companion does not need (crawlers, the
// weather API, Cloudflare gateway settings) are ignored.
type Config struct {
	Version   int                 `json:"version"`
	Providers map[string]Provider `json:"providers"`
}

// Decrypt decrypts an OpenSSL `enc -aes-256-cbc -pbkdf2 -iter 100000 -md sha256 -a`
// blob (base64, possibly wrapped over several lines) with password.
//
// It returns an error for a malformed container, a wrong password (detected through
// the PKCS#7 padding check) or a payload that is not valid UTF-8 JSON.
func Decrypt(blob, password string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(blob), ""))
	if err != nil {
		return nil, fmt.Errorf("vault is not valid base64: %w", err)
	}
	if len(raw) < 32 || !bytes.Equal(raw[:8], opensslMagic) {
		return nil, errors.New("vault is not an OpenSSL salted container")
	}
	salt, body := raw[8:16], raw[16:]
	if len(body)%aes.BlockSize != 0 {
		return nil, errors.New("vault ciphertext has an invalid length")
	}

	// 48 bytes = 32-byte AES key + 16-byte IV, as derived by `openssl enc -pbkdf2`.
	keyIV, err := pbkdf2.Key(sha256.New, password, salt, pbkdf2Iterations, 48)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(keyIV[:32])
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(body))
	cipher.NewCBCDecrypter(block, keyIV[32:]).CryptBlocks(plain, body)

	// PKCS#7 padding: its validity is how a wrong password is detected.
	pad := int(plain[len(plain)-1])
	if pad == 0 || pad > aes.BlockSize || pad > len(plain) {
		return nil, errors.New("wrong vault password or corrupted vault")
	}
	for _, b := range plain[len(plain)-pad:] {
		if int(b) != pad {
			return nil, errors.New("wrong vault password or corrupted vault")
		}
	}
	return plain[:len(plain)-pad], nil
}

// Parse decodes a decrypted vault.
func Parse(plain []byte) (*Config, error) {
	var cfg Config
	if err := json.Unmarshal(plain, &cfg); err != nil {
		return nil, fmt.Errorf("decrypted vault is not valid JSON: %w", err)
	}
	if len(cfg.Providers) == 0 {
		return nil, errors.New("decrypted vault has no providers")
	}
	return &cfg, nil
}

// Fetch downloads the encrypted vault from the ai-proxy Worker.
//
// The Worker re-encrypts the vault for the caller only when the request carries
// `Authorization: Bearer <token>`; the token is then also the decryption password.
func Fetch(ctx context.Context, client *http.Client, baseURL, token string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/ai.json.enc", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("vault download failed: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20)) // a vault is a few hundred KB
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("vault download failed: HTTP %d", resp.StatusCode)
	}
	return string(body), nil
}

// Load downloads, decrypts and parses the vault in one step. The token is used both
// as the Bearer credential and as the decryption password.
func Load(ctx context.Context, client *http.Client, baseURL, token string) (*Config, error) {
	blob, err := Fetch(ctx, client, baseURL, token)
	if err != nil {
		return nil, err
	}
	plain, err := Decrypt(blob, token)
	if err != nil {
		return nil, err
	}
	return Parse(plain)
}

// Encrypt produces the container Decrypt reads: the same as `openssl enc -aes-256-cbc
// -pbkdf2 -iter 100000 -md sha256 -a`, wrapped at 64 columns. It exists for tests and
// tools that need to stand in for the ai-proxy Worker; the sync itself never encrypts.
func Encrypt(plain, password string) (string, error) {
	salt := make([]byte, 8)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	keyIV, err := pbkdf2.Key(sha256.New, password, salt, pbkdf2Iterations, 48)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(keyIV[:32])
	if err != nil {
		return "", err
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	padded := append([]byte(plain), bytes.Repeat([]byte{byte(pad)}, pad)...)
	body := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, keyIV[32:]).CryptBlocks(body, padded)

	b64 := base64.StdEncoding.EncodeToString(append(append(append([]byte{}, opensslMagic...), salt...), body...))
	var wrapped strings.Builder
	for i := 0; i < len(b64); i += 64 {
		wrapped.WriteString(b64[i:min(i+64, len(b64))] + "\n")
	}
	return wrapped.String(), nil
}
