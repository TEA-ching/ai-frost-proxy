// Package desired converts a decrypted ai-proxy vault into the Bifrost configuration it
// describes: which providers exist, how to reach them, and which API keys they hold.
//
// It is a pure function of the vault (plus options and the clock), which makes it easy
// to test; talking to Bifrost is the job of the bifrostapi and reconcile packages.
package desired

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/TEA-ching/ai-frost-proxy/companion/vault-sync/internal/vault"
)

// ManagedPrefix starts the ID of every key this tool creates. Reconciliation only ever
// deletes keys carrying it, so keys added by hand in Bifrost are never touched.
const ManagedPrefix = "fv-"

// standardProviders are the provider names Bifrost implements natively
// (schemas.StandardProviders). A provider with one of these names MUST be configured as
// that native provider: Bifrost refuses a custom provider named like a standard one.
//
// This list is copied from Bifrost, which this module deliberately does not import; the
// test in transports/frost/listsguard fails if it drifts after an upstream update.
var standardProviders = map[string]bool{
	"anthropic": true, "azure": true, "bedrock": true, "bedrock_mantle": true, "sagemaker": true,
	"cerebras": true, "cohere": true, "deepseek": true, "gemini": true, "groq": true,
	"mistral": true, "ollama": true, "opencode-go": true, "opencode-zen": true, "openai": true,
	"parasail": true, "perplexity": true, "sgl": true, "vertex": true, "openrouter": true,
	"elevenlabs": true, "huggingface": true, "nebius": true, "xai": true, "replicate": true,
	"vllm": true, "runway": true, "runware": true, "fireworks": true, "sarvam": true,
	"wafer": true, "github-copilot": true, "databricks": true, "cloudflare": true,
	"typesafe": true, "minimax": true, "byteplus": true, "machgen": true, "baseten": true,
	"kimchi": true, "soniox": true,
}

// supportedBaseTypes are the provider types Bifrost accepts as the base of a CUSTOM
// provider (schemas.SupportedBaseProviders): narrower than the standard providers (Mistral,
// for instance, is not one). Also checked by transports/frost/listsguard.
var supportedBaseTypes = map[string]bool{
	"anthropic": true, "bedrock": true, "cohere": true, "gemini": true, "openai": true,
	"huggingface": true, "replicate": true, "typesafe": true,
}

// baseTypeFor returns the Bifrost base provider type to build a custom provider of the given
// vault protocol on. A protocol that is not a supported base type is treated as
// OpenAI-compatible: that is how every such provider in practice speaks (Mistral's API
// included), at the price of losing provider-specific features.
func baseTypeFor(protocol string) string {
	if p := strings.ToLower(protocol); supportedBaseTypes[p] {
		return p
	}
	return "openai"
}

// versionSegment matches a trailing API-version path segment such as /v1, /v1beta, /v2.
var versionSegment = regexp.MustCompile(`/v\d+(alpha|beta)?\d*$`)

// Options tunes the conversion. The zero value is not useful: start from DefaultOptions.
type Options struct {
	// MaxRetries, RetryBackoffInitialMS and RetryBackoffMaxMS become each provider's
	// network_config. A rate limit only rotates to another key within max_retries, so
	// this must be > 0 for key rotation to work on 429s.
	MaxRetries            int
	RetryBackoffInitialMS int
	RetryBackoffMaxMS     int
	// Weights gives the selection weight of a key per vault key type. Unknown types
	// weigh 1.
	Weights map[string]float64
	// RestrictModels limits each key to the models listed in the vault instead of "*".
	RestrictModels bool
	// AllowPrivate names the providers whose endpoint may be on a private network
	// (127.0.0.1, 10.x, in-cluster services). Bifrost refuses such endpoints otherwise,
	// as an SSRF protection.
	AllowPrivate map[string]bool
	// Now is the clock used to decide whether a quota reset is still in the future.
	Now func() time.Time
}

// DefaultOptions returns production defaults: paid keys are preferred over free ones.
func DefaultOptions() Options {
	return Options{
		MaxRetries:            3,
		RetryBackoffInitialMS: 200,
		RetryBackoffMaxMS:     5000,
		Weights:               map[string]float64{"free": 1, "paid": 2, "premium": 3, "unlimited": 3},
		Now:                   time.Now,
	}
}

// Key is the desired state of one API key.
type Key struct {
	// ID is stable: derived from the provider and the secret, so a rotated secret is a
	// new key and an unchanged one keeps its identity (and its health history).
	ID string
	// Name is unique across providers (Bifrost requires it) and secret-free.
	Name    string
	Value   string
	Models  []string
	Weight  float64
	Enabled bool
}

// Provider is the desired state of one Bifrost provider.
type Provider struct {
	// Name is the Bifrost provider name (the vault provider id).
	Name string
	// BaseType is the Bifrost base provider type speaking the provider's protocol.
	BaseType string
	// Custom is true when the provider needs a custom_provider_config (its name is not
	// a Bifrost standard provider).
	Custom bool
	// BaseURL is the endpoint in the form Bifrost expects: without its trailing version
	// segment, except for Gemini (see baseURLFor).
	BaseURL   string
	UserAgent string
	// AllowPrivate lets the endpoint resolve to a private network address.
	AllowPrivate bool
	Keys         []Key
}

// Build converts the vault. Providers without any key are skipped (nothing could be
// called); results are sorted by name so output is deterministic.
func Build(cfg *vault.Config, opts Options) []Provider {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	var out []Provider
	for name, vp := range cfg.Providers {
		keys := buildKeys(name, vp, opts, now())
		if len(keys) == 0 {
			continue
		}
		base := baseTypeFor(vp.Protocol)
		custom := !standardProviders[name]
		if !custom {
			// A native provider is its own base type, whatever the vault protocol says.
			base = name
		}
		out = append(out, Provider{
			Name:         name,
			BaseType:     base,
			Custom:       custom,
			BaseURL:      baseURLFor(base, vp.Endpoint),
			UserAgent:    vp.UserAgent,
			AllowPrivate: opts.AllowPrivate[name],
			Keys:         keys,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// baseURLFor returns the base URL Bifrost wants for a provider of the given base type.
//
// Most providers append their versioned path themselves (/v1/chat/completions, /v2/chat,
// /v1/messages), so the vault endpoint's version suffix must go. Gemini is the exception:
// Bifrost's own default base is https://generativelanguage.googleapis.com/v1beta and it
// appends only /models/<model>:generateContent, so there the version must stay.
func baseURLFor(baseType, endpoint string) string {
	if baseType == "gemini" {
		return strings.TrimRight(strings.TrimSpace(endpoint), "/")
	}
	return TrimVersion(endpoint)
}

// TrimVersion removes the trailing slash and API-version segment of an endpoint:
// vault endpoints look like https://api.groq.com/openai/v1 while Bifrost wants the host
// part (https://api.groq.com/openai) and appends /v1/... itself.
func TrimVersion(endpoint string) string {
	e := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	return versionSegment.ReplaceAllString(e, "")
}

func buildKeys(provider string, vp vault.Provider, opts Options, now time.Time) []Key {
	var models []string
	if opts.RestrictModels {
		for _, m := range vp.Models {
			models = append(models, m.ID)
		}
	}
	if len(models) == 0 {
		models = []string{"*"}
	}

	seen := map[string]bool{}
	var keys []Key
	for _, vk := range vp.Keys {
		if vk.Key == "" || seen[vk.Key] {
			continue // empty or duplicated secret
		}
		seen[vk.Key] = true

		weight := 1.0
		if w, ok := opts.Weights[vk.Type]; ok && w > 0 {
			weight = w
		}
		keys = append(keys, Key{
			ID:      keyID(provider, vk.Key),
			Name:    keyName(provider, vk),
			Value:   vk.Key,
			Models:  models,
			Weight:  weight,
			Enabled: usable(vk, now),
		})
	}
	return keys
}

// usable reports whether a key may serve requests now: not expired, and not waiting for
// a quota reset that is still in the future.
func usable(k vault.Key, now time.Time) bool {
	if k.Type == "expired" {
		return false
	}
	if k.QuotaResetAt != "" {
		if reset, err := time.Parse(time.RFC3339, k.QuotaResetAt); err == nil && now.Before(reset) {
			return false
		}
	}
	return true
}

// keyID returns the stable ID of a key.
func keyID(provider, secret string) string {
	sum := sha256.Sum256([]byte(provider + "\x00" + secret))
	return ManagedPrefix + hex.EncodeToString(sum[:])[:20]
}

// keyName builds a unique, secret-free display name: provider, the owner's mailbox (the
// part before "@", to keep domains out of logs) and the last 6 characters of the
// secret, the same hint the ai-proxy dashboard shows.
func keyName(provider string, k vault.Key) string {
	owner := k.Owner
	if i := strings.Index(owner, "@"); i > 0 {
		owner = owner[:i]
	}
	if owner == "" {
		owner = "unknown"
	}
	suffix := k.Key
	if len(suffix) > 6 {
		suffix = suffix[len(suffix)-6:]
	}
	return provider + ":" + owner + ":" + suffix
}
