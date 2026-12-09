// Command vault-sync keeps a Bifrost gateway configured from the ai-proxy vault.
//
// It downloads the encrypted vault from the ai-proxy Worker, decrypts it in memory,
// converts it into Bifrost providers and API keys, and reconciles the gateway through
// its management API. It runs forever as a sidecar (or once, with -interval 0).
//
// The decrypted vault is never written to disk and never logged.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/TEA-ching/ai-frost-proxy/companion/vault-sync/internal/bifrostapi"
	"github.com/TEA-ching/ai-frost-proxy/companion/vault-sync/internal/desired"
	"github.com/TEA-ching/ai-frost-proxy/companion/vault-sync/internal/reconcile"
	"github.com/TEA-ching/ai-frost-proxy/companion/vault-sync/internal/vault"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	cfg, err := parseConfig(os.Args[1:], os.Getenv, readFile)
	if err != nil {
		log.Error("invalid configuration", "error", err)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, cfg, log); err != nil {
		log.Error("vault-sync stopped", "error", err)
		os.Exit(1)
	}
}

// run waits for the gateway, then syncs once or forever depending on cfg.interval.
func run(ctx context.Context, cfg config, log *slog.Logger) error {
	httpClient := &http.Client{Timeout: 60 * time.Second}
	api := bifrostapi.New(cfg.bifrostURL, cfg.adminUser, cfg.adminPassword, httpClient)

	if err := waitForGateway(ctx, httpClient, cfg.bifrostURL, cfg.wait); err != nil {
		return err
	}

	ready := false
	for {
		rep, err := syncOnce(ctx, cfg, httpClient, api)
		switch {
		case err != nil:
			log.Error("sync failed", "error", err)
			if cfg.interval == 0 {
				return err
			}
		default:
			log.Info("sync complete", "changes", rep.String(), "dry_run", cfg.dryRun)
			if !ready {
				ready = markReady(cfg.readyFile, log)
			}
			if cfg.interval == 0 {
				return nil
			}
		}

		// After a failure retry sooner than a full interval, so a transient outage
		// (gateway restarting, Worker unreachable) heals quickly.
		wait := cfg.interval
		if err != nil && wait > 30*time.Second {
			wait = 30 * time.Second
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

// syncOnce performs one download, conversion and reconciliation.
func syncOnce(ctx context.Context, cfg config, httpClient *http.Client, api reconcile.API) (reconcile.Report, error) {
	v, err := vault.Load(ctx, httpClient, cfg.vaultURL, cfg.vaultToken)
	if err != nil {
		return reconcile.Report{}, err
	}
	opts := desired.DefaultOptions()
	opts.RestrictModels = cfg.restrictModels
	opts.AllowPrivate = map[string]bool{}
	for _, name := range cfg.allowPrivate {
		opts.AllowPrivate[name] = true
	}
	want := desired.Build(v, opts)

	return reconcile.Run(ctx, api, want, reconcile.Options{
		MaxRetries:            cfg.maxRetries,
		RetryBackoffInitialMS: opts.RetryBackoffInitialMS,
		RetryBackoffMaxMS:     opts.RetryBackoffMaxMS,
		ForceProviders:        cfg.force,
		DryRun:                cfg.dryRun,
	})
}

// waitForGateway polls /health until it answers 200 or the timeout expires.
func waitForGateway(ctx context.Context, client *http.Client, baseURL string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/health", nil)
		if err != nil {
			return err
		}
		if resp, err := client.Do(req); err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("gateway at %s not healthy after %s", baseURL, timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// markReady creates the readiness file used by Kubernetes exec probes.
func markReady(path string, log *slog.Logger) bool {
	if path == "" {
		return true
	}
	if err := os.WriteFile(path, []byte(time.Now().UTC().Format(time.RFC3339)), 0o600); err != nil {
		log.Warn("could not write the readiness file", "path", path, "error", err)
		return false
	}
	return true
}
