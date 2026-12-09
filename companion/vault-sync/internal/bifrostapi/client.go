// Package bifrostapi is a small client for the parts of Bifrost's management REST API
// the synchroniser needs: providers and their API keys.
//
// Authentication: Bifrost logs an admin in with POST /api/session/login and returns the
// session token in a `token` cookie; every later call sends it as a Bearer credential.
// The client logs in lazily and once more when a call answers 401 (expired session).
package bifrostapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
)

// NetworkConfig is the subset of a provider's network configuration we manage.
type NetworkConfig struct {
	BaseURL             string            `json:"base_url"`
	MaxRetries          int               `json:"max_retries"`
	RetryBackoffInitial int               `json:"retry_backoff_initial"`
	RetryBackoffMax     int               `json:"retry_backoff_max"`
	ExtraHeaders        map[string]string `json:"extra_headers,omitempty"`
	AllowPrivateNetwork bool              `json:"allow_private_network,omitempty"`
}

// CustomProviderConfig makes a provider a custom one built on a standard base type.
type CustomProviderConfig struct {
	BaseProviderType string `json:"base_provider_type"`
}

// ConcurrencyAndBufferSize is required by Bifrost when updating a provider.
type ConcurrencyAndBufferSize struct {
	Concurrency int `json:"concurrency"`
	BufferSize  int `json:"buffer_size"`
}

// ProviderPayload is the body of provider creation (POST) and update (PUT).
type ProviderPayload struct {
	// Provider names the provider on creation; ignored by update (the name is in the URL).
	Provider                 string                    `json:"provider,omitempty"`
	NetworkConfig            NetworkConfig             `json:"network_config"`
	ConcurrencyAndBufferSize *ConcurrencyAndBufferSize `json:"concurrency_and_buffer_size,omitempty"`
	CustomProviderConfig     *CustomProviderConfig     `json:"custom_provider_config,omitempty"`
}

// ProviderInfo is a provider as listed by Bifrost. Header values and key secrets are
// redacted by Bifrost, so they are never compared.
type ProviderInfo struct {
	Name                     string                    `json:"name"`
	NetworkConfig            NetworkConfig             `json:"network_config"`
	ConcurrencyAndBufferSize *ConcurrencyAndBufferSize `json:"concurrency_and_buffer_size"`
	CustomProviderConfig     *CustomProviderConfig     `json:"custom_provider_config"`
}

// KeyPayload is the body of key creation and update.
type KeyPayload struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Value   string   `json:"value"`
	Models  []string `json:"models"`
	Weight  float64  `json:"weight"`
	Enabled bool     `json:"enabled"`
}

// KeyInfo is a key as listed by Bifrost (its value is redacted).
type KeyInfo struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Models  []string `json:"models"`
	Weight  float64  `json:"weight"`
	Enabled *bool    `json:"enabled"`
}

// IsEnabled reports whether the key is enabled (Bifrost's default is true).
func (k KeyInfo) IsEnabled() bool { return k.Enabled == nil || *k.Enabled }

// Client talks to one Bifrost gateway. It is safe for concurrent use.
type Client struct {
	BaseURL  string
	Username string
	Password string
	HTTP     *http.Client

	mu    sync.Mutex
	token string
}

// New builds a client. A nil httpClient uses http.DefaultClient.
func New(baseURL, username, password string, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), Username: username, Password: password, HTTP: httpClient}
}

// Login opens a session and stores its token.
func (c *Client) Login(ctx context.Context) error {
	body, _ := json.Marshal(map[string]string{"username": c.Username, "password": c.Password})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/session/login", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("bifrost login failed: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("bifrost login failed: HTTP %d", resp.StatusCode)
	}
	for _, ck := range resp.Cookies() {
		if ck.Name == "token" && ck.Value != "" {
			c.mu.Lock()
			c.token = ck.Value
			c.mu.Unlock()
			return nil
		}
	}
	return errors.New("bifrost login succeeded but returned no session token")
}

// do sends one authenticated request and decodes a JSON answer into out (if non-nil).
// A 401 triggers a single re-login and retry.
func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return err
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		c.mu.Lock()
		token := c.token
		c.mu.Unlock()
		if token == "" {
			if err := c.Login(ctx); err != nil {
				return err
			}
			c.mu.Lock()
			token = c.token
			c.mu.Unlock()
		}

		req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return fmt.Errorf("%s %s: %w", method, path, err)
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()

		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			c.mu.Lock()
			c.token = "" // expired session: log in again
			c.mu.Unlock()
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return &HTTPError{Method: method, Path: path, Status: resp.StatusCode, Body: truncate(string(data), 300)}
		}
		if out != nil && len(data) > 0 {
			if err := json.Unmarshal(data, out); err != nil {
				return fmt.Errorf("%s %s: invalid JSON answer: %w", method, path, err)
			}
		}
		return nil
	}
	return errors.New("unreachable")
}

// HTTPError is a non-2xx answer from Bifrost.
type HTTPError struct {
	Method, Path string
	Status       int
	Body         string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.Path, e.Status, e.Body)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// ListProviders returns every provider.
func (c *Client) ListProviders(ctx context.Context) ([]ProviderInfo, error) {
	var out struct {
		Providers []ProviderInfo `json:"providers"`
	}
	err := c.do(ctx, http.MethodGet, "/api/providers", nil, &out)
	return out.Providers, err
}

// ListKeys returns the keys of one provider.
func (c *Client) ListKeys(ctx context.Context, provider string) ([]KeyInfo, error) {
	var out struct {
		Keys []KeyInfo `json:"keys"`
	}
	err := c.do(ctx, http.MethodGet, "/api/providers/"+url.PathEscape(provider)+"/keys", nil, &out)
	return out.Keys, err
}

// CreateProvider creates a provider.
func (c *Client) CreateProvider(ctx context.Context, p ProviderPayload) error {
	return c.do(ctx, http.MethodPost, "/api/providers", p, nil)
}

// UpdateProvider updates a provider's configuration.
func (c *Client) UpdateProvider(ctx context.Context, name string, p ProviderPayload) error {
	return c.do(ctx, http.MethodPut, "/api/providers/"+url.PathEscape(name), p, nil)
}

// DeleteProvider deletes a provider and its keys.
func (c *Client) DeleteProvider(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/api/providers/"+url.PathEscape(name), nil, nil)
}

// CreateKey adds a key to a provider.
func (c *Client) CreateKey(ctx context.Context, provider string, k KeyPayload) error {
	return c.do(ctx, http.MethodPost, "/api/providers/"+url.PathEscape(provider)+"/keys", k, nil)
}

// UpdateKey updates a key.
func (c *Client) UpdateKey(ctx context.Context, provider string, k KeyPayload) error {
	return c.do(ctx, http.MethodPut, "/api/providers/"+url.PathEscape(provider)+"/keys/"+url.PathEscape(k.ID), k, nil)
}

// DeleteKey removes a key.
func (c *Client) DeleteKey(ctx context.Context, provider, id string) error {
	return c.do(ctx, http.MethodDelete, "/api/providers/"+url.PathEscape(provider)+"/keys/"+url.PathEscape(id), nil, nil)
}
