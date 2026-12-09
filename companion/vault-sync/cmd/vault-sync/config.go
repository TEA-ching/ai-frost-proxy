package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
)

// config is the runtime configuration. Every value can come from a flag or an
// environment variable; secrets can also come from a file (`*_FILE`), which is how
// Kubernetes mounts Secrets.
type config struct {
	vaultURL      string
	vaultToken    string
	bifrostURL    string
	adminUser     string
	adminPassword string

	interval  time.Duration // 0 = sync once and exit
	wait      time.Duration // how long to wait for the gateway at startup
	readyFile string        // created after the first successful sync (for probes)
	dryRun    bool
	force     bool // force-update providers (picks up a changed User-Agent)

	maxRetries     int
	restrictModels bool
	allowPrivate   []string // providers allowed to use a private-network endpoint
}

// parseConfig reads the configuration from args and getenv (os.Getenv in production).
func parseConfig(args []string, getenv func(string) string, readFile func(string) ([]byte, error)) (config, error) {
	def := func(env, fallback string) string {
		if v := getenv(env); v != "" {
			return v
		}
		return fallback
	}
	// secret returns NAME, or the content of the file named by NAME_FILE.
	secret := func(name string) (string, error) {
		if v := getenv(name); v != "" {
			return v, nil
		}
		if path := getenv(name + "_FILE"); path != "" {
			b, err := readFile(path)
			if err != nil {
				return "", fmt.Errorf("reading %s_FILE: %w", name, err)
			}
			return strings.TrimSpace(string(b)), nil
		}
		return "", nil
	}

	var c config
	fs := flag.NewFlagSet("vault-sync", flag.ContinueOnError)
	fs.StringVar(&c.vaultURL, "vault-url", def("VAULT_URL", "https://ai-proxy.inet.pp.ua"), "ai-proxy Worker base URL (VAULT_URL)")
	fs.StringVar(&c.bifrostURL, "bifrost-url", def("BIFROST_URL", "http://127.0.0.1:8080"), "Bifrost gateway base URL (BIFROST_URL)")
	fs.DurationVar(&c.interval, "interval", durationEnv(getenv, "SYNC_INTERVAL", 5*time.Minute), "time between syncs; 0 syncs once and exits (SYNC_INTERVAL)")
	fs.DurationVar(&c.wait, "wait", durationEnv(getenv, "WAIT_BIFROST", 2*time.Minute), "how long to wait for the gateway at startup (WAIT_BIFROST)")
	fs.StringVar(&c.readyFile, "ready-file", def("READY_FILE", "/tmp/vault-sync.ready"), "file created after the first successful sync (READY_FILE)")
	fs.BoolVar(&c.dryRun, "dry-run", false, "log what would change without changing anything")
	fs.BoolVar(&c.force, "force-providers", false, "update every provider on each sync")
	fs.IntVar(&c.maxRetries, "max-retries", intEnv(getenv, "MAX_RETRIES", 3), "per-provider max_retries; a rate limit only rotates keys within it (MAX_RETRIES)")
	var allowPrivate string
	fs.StringVar(&allowPrivate, "allow-private", def("ALLOW_PRIVATE_PROVIDERS", ""), "comma-separated providers allowed to use a private-network endpoint, e.g. ollama (ALLOW_PRIVATE_PROVIDERS)")
	fs.BoolVar(&c.restrictModels, "restrict-models", false, "limit each key to the vault's model list instead of every model")
	if err := fs.Parse(args); err != nil {
		return c, err
	}

	for _, name := range strings.Split(allowPrivate, ",") {
		if name = strings.TrimSpace(name); name != "" {
			c.allowPrivate = append(c.allowPrivate, name)
		}
	}

	var err error
	if c.vaultToken, err = secret("VAULT_TOKEN"); err != nil {
		return c, err
	}
	if c.adminPassword, err = secret("BIFROST_ADMIN_PASSWORD"); err != nil {
		return c, err
	}
	c.adminUser = def("BIFROST_ADMIN_USER", "admin")

	switch {
	case c.vaultToken == "":
		return c, errors.New("VAULT_TOKEN (or VAULT_TOKEN_FILE) is required: it authenticates to the vault and decrypts it")
	case c.adminPassword == "":
		return c, errors.New("BIFROST_ADMIN_PASSWORD (or BIFROST_ADMIN_PASSWORD_FILE) is required")
	case c.interval < 0:
		return c, errors.New("the interval must not be negative")
	case c.maxRetries < 1:
		return c, errors.New("max-retries must be at least 1: with 0 a rate limit never rotates to another key")
	}
	return c, nil
}

func durationEnv(getenv func(string) string, name string, def time.Duration) time.Duration {
	if v := getenv(name); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

func intEnv(getenv func(string) string, name string, def int) int {
	var n int
	if v := getenv(name); v != "" {
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil {
			return n
		}
	}
	return def
}

// readFile is os.ReadFile, a variable so tests can replace it.
var readFile = os.ReadFile
