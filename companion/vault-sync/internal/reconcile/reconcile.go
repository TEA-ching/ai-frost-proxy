// Package reconcile brings a Bifrost gateway in line with the desired configuration
// computed from the vault: it creates what is missing, corrects what drifted and removes
// what the vault no longer lists, touching only objects this tool created.
package reconcile

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/TEA-ching/ai-frost-proxy/companion/vault-sync/internal/bifrostapi"
	"github.com/TEA-ching/ai-frost-proxy/companion/vault-sync/internal/desired"
)

// API is the part of the Bifrost client reconciliation needs (an interface so tests can
// use an in-memory fake).
type API interface {
	ListProviders(ctx context.Context) ([]bifrostapi.ProviderInfo, error)
	ListKeys(ctx context.Context, provider string) ([]bifrostapi.KeyInfo, error)
	CreateProvider(ctx context.Context, p bifrostapi.ProviderPayload) error
	UpdateProvider(ctx context.Context, name string, p bifrostapi.ProviderPayload) error
	DeleteProvider(ctx context.Context, name string) error
	CreateKey(ctx context.Context, provider string, k bifrostapi.KeyPayload) error
	UpdateKey(ctx context.Context, provider string, k bifrostapi.KeyPayload) error
	DeleteKey(ctx context.Context, provider, id string) error
}

// Options tunes reconciliation.
type Options struct {
	// Network is applied to every provider (retries and backoff).
	MaxRetries            int
	RetryBackoffInitialMS int
	RetryBackoffMaxMS     int
	// ForceProviders updates every provider on each run, even without a detectable drift.
	// Needed to pick up a changed User-Agent: Bifrost redacts header values, so they
	// cannot be compared.
	ForceProviders bool
	// DryRun computes the report without calling any mutating endpoint.
	DryRun bool
}

// Report counts what a run did (or, in dry-run mode, would do).
type Report struct {
	ProvidersCreated, ProvidersUpdated, ProvidersDeleted int
	KeysCreated, KeysUpdated, KeysDeleted                int
}

// Changed reports whether anything was (or would be) modified.
func (r Report) Changed() bool { return r != Report{} }

func (r Report) String() string {
	return fmt.Sprintf("providers +%d ~%d -%d, keys +%d ~%d -%d",
		r.ProvidersCreated, r.ProvidersUpdated, r.ProvidersDeleted, r.KeysCreated, r.KeysUpdated, r.KeysDeleted)
}

// Run reconciles api with want. It never stops at the first failure: every provider and
// key is attempted and the failures are returned together, so one bad key cannot block
// the rest of a sync.
//
// It refuses an empty desired set: pruning against it would delete every managed
// provider, which is what a vault read error must never cause.
func Run(ctx context.Context, api API, want []desired.Provider, opts Options) (Report, error) {
	var rep Report
	if len(want) == 0 {
		return rep, errors.New("refusing to reconcile an empty configuration (it would delete every managed provider)")
	}
	existing, err := api.ListProviders(ctx)
	if err != nil {
		return rep, fmt.Errorf("listing providers: %w", err)
	}
	have := make(map[string]bifrostapi.ProviderInfo, len(existing))
	for _, p := range existing {
		have[p.Name] = p
	}

	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	wanted := make(map[string]bool, len(want))

	for _, p := range want {
		wanted[p.Name] = true
		payload := providerPayload(p, opts)

		cur, exists := have[p.Name]
		switch {
		case !exists:
			rep.ProvidersCreated++
			if !opts.DryRun {
				if err := api.CreateProvider(ctx, payload); err != nil {
					fail("creating provider %s: %v", p.Name, err)
					continue // its keys cannot be added to a provider that does not exist
				}
			}
		case opts.ForceProviders || providerDrifted(cur, payload):
			rep.ProvidersUpdated++
			if !opts.DryRun {
				// Bifrost requires the concurrency section on update: keep the current one.
				payload.ConcurrencyAndBufferSize = cur.ConcurrencyAndBufferSize
				if err := api.UpdateProvider(ctx, p.Name, payload); err != nil {
					fail("updating provider %s: %v", p.Name, err)
				}
			}
		}

		var curKeys []bifrostapi.KeyInfo
		if exists {
			if curKeys, err = api.ListKeys(ctx, p.Name); err != nil {
				fail("listing keys of %s: %v", p.Name, err)
				continue
			}
		}
		reconcileKeys(ctx, api, p, curKeys, opts, &rep, fail)
	}

	// Providers the vault no longer lists: remove those this tool owns entirely.
	for name := range have {
		if wanted[name] {
			continue
		}
		keys, err := api.ListKeys(ctx, name)
		if err != nil {
			fail("listing keys of %s: %v", name, err)
			continue
		}
		if len(keys) == 0 || !allManaged(keys) {
			// Hand-made provider (e.g. an in-cluster Ollama): leave it alone, but still
			// retire its managed keys if it happens to hold any.
			reconcileKeys(ctx, api, desired.Provider{Name: name}, keys, opts, &rep, fail)
			continue
		}
		rep.ProvidersDeleted++
		rep.KeysDeleted += len(keys)
		if !opts.DryRun {
			if err := api.DeleteProvider(ctx, name); err != nil {
				fail("deleting provider %s: %v", name, err)
			}
		}
	}
	return rep, errors.Join(errs...)
}

// reconcileKeys diffs one provider's keys by ID.
func reconcileKeys(ctx context.Context, api API, p desired.Provider, cur []bifrostapi.KeyInfo, opts Options, rep *Report, fail func(string, ...any)) {
	have := make(map[string]bifrostapi.KeyInfo, len(cur))
	for _, k := range cur {
		have[k.ID] = k
	}
	wanted := make(map[string]bool, len(p.Keys))

	for _, k := range p.Keys {
		wanted[k.ID] = true
		payload := bifrostapi.KeyPayload{ID: k.ID, Name: k.Name, Value: k.Value, Models: k.Models, Weight: k.Weight, Enabled: k.Enabled}
		existing, ok := have[k.ID]
		switch {
		case !ok:
			rep.KeysCreated++
			if !opts.DryRun {
				if err := api.CreateKey(ctx, p.Name, payload); err != nil {
					fail("creating key %s of %s: %v", k.Name, p.Name, err)
				}
			}
		case keyDrifted(existing, k):
			rep.KeysUpdated++
			if !opts.DryRun {
				if err := api.UpdateKey(ctx, p.Name, payload); err != nil {
					fail("updating key %s of %s: %v", k.Name, p.Name, err)
				}
			}
		}
	}

	// Keys we created that the vault no longer lists. Keys added by hand are kept.
	for id, k := range have {
		if wanted[id] || !strings.HasPrefix(id, desired.ManagedPrefix) {
			continue
		}
		rep.KeysDeleted++
		if !opts.DryRun {
			if err := api.DeleteKey(ctx, p.Name, id); err != nil {
				fail("deleting key %s of %s: %v", k.Name, p.Name, err)
			}
		}
	}
}

func allManaged(keys []bifrostapi.KeyInfo) bool {
	for _, k := range keys {
		if !strings.HasPrefix(k.ID, desired.ManagedPrefix) {
			return false
		}
	}
	return true
}

// providerPayload builds the provider body from the desired state.
func providerPayload(p desired.Provider, opts Options) bifrostapi.ProviderPayload {
	nc := bifrostapi.NetworkConfig{
		BaseURL:             p.BaseURL,
		MaxRetries:          opts.MaxRetries,
		RetryBackoffInitial: opts.RetryBackoffInitialMS,
		RetryBackoffMax:     opts.RetryBackoffMaxMS,
		AllowPrivateNetwork: p.AllowPrivate,
	}
	if p.UserAgent != "" {
		nc.ExtraHeaders = map[string]string{"User-Agent": p.UserAgent}
	}
	payload := bifrostapi.ProviderPayload{Provider: p.Name, NetworkConfig: nc}
	if p.Custom {
		payload.CustomProviderConfig = &bifrostapi.CustomProviderConfig{BaseProviderType: p.BaseType}
	}
	return payload
}

// providerDrifted compares what Bifrost reports with what we want. Header values are
// redacted by Bifrost and so excluded (see Options.ForceProviders).
func providerDrifted(cur bifrostapi.ProviderInfo, want bifrostapi.ProviderPayload) bool {
	if cur.NetworkConfig.BaseURL != want.NetworkConfig.BaseURL ||
		cur.NetworkConfig.MaxRetries != want.NetworkConfig.MaxRetries ||
		cur.NetworkConfig.RetryBackoffInitial != want.NetworkConfig.RetryBackoffInitial ||
		cur.NetworkConfig.RetryBackoffMax != want.NetworkConfig.RetryBackoffMax ||
		cur.NetworkConfig.AllowPrivateNetwork != want.NetworkConfig.AllowPrivateNetwork {
		return true
	}
	curBase, wantBase := "", ""
	if cur.CustomProviderConfig != nil {
		curBase = cur.CustomProviderConfig.BaseProviderType
	}
	if want.CustomProviderConfig != nil {
		wantBase = want.CustomProviderConfig.BaseProviderType
	}
	return curBase != wantBase
}

// keyDrifted compares what Bifrost reports with what we want. The secret is redacted by
// Bifrost, but it is part of the key ID, so equal IDs mean equal secrets.
func keyDrifted(cur bifrostapi.KeyInfo, want desired.Key) bool {
	return cur.Name != want.Name ||
		cur.Weight != want.Weight ||
		cur.IsEnabled() != want.Enabled ||
		!sameSet(cur.Models, want.Models)
}

func sameSet(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}
