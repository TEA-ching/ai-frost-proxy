package main

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func envFrom(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func noFiles(string) ([]byte, error) { return nil, errors.New("no such file") }

func TestDefaultsAndRequiredSecrets(t *testing.T) {
	if _, err := parseConfig(nil, envFrom(nil), noFiles); err == nil || !strings.Contains(err.Error(), "VAULT_TOKEN") {
		t.Fatalf("the vault token is required, got %v", err)
	}
	c, err := parseConfig(nil, envFrom(map[string]string{"VAULT_TOKEN": "t", "BIFROST_ADMIN_PASSWORD": "p"}), noFiles)
	if err != nil {
		t.Fatal(err)
	}
	if c.vaultURL != "https://ai-proxy.inet.pp.ua" || c.bifrostURL != "http://127.0.0.1:8080" || c.adminUser != "admin" ||
		c.interval != 5*time.Minute || c.maxRetries != 3 {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

func TestSecretsFromFiles(t *testing.T) {
	files := map[string]string{"/run/token": "file-token\n", "/run/pw": " file-pass "}
	read := func(p string) ([]byte, error) {
		if v, ok := files[p]; ok {
			return []byte(v), nil
		}
		return nil, errors.New("missing")
	}
	c, err := parseConfig(nil, envFrom(map[string]string{"VAULT_TOKEN_FILE": "/run/token", "BIFROST_ADMIN_PASSWORD_FILE": "/run/pw"}), read)
	if err != nil {
		t.Fatal(err)
	}
	if c.vaultToken != "file-token" || c.adminPassword != "file-pass" {
		t.Fatalf("file secrets must be trimmed: %q %q", c.vaultToken, c.adminPassword)
	}
}

func TestEnvironmentBeatsNothingAndFlagsBeatEnvironment(t *testing.T) {
	env := envFrom(map[string]string{"VAULT_TOKEN": "t", "BIFROST_ADMIN_PASSWORD": "p", "SYNC_INTERVAL": "10m", "BIFROST_URL": "http://env"})
	c, err := parseConfig([]string{"-interval", "0", "-dry-run"}, env, noFiles)
	if err != nil {
		t.Fatal(err)
	}
	if c.interval != 0 || !c.dryRun || c.bifrostURL != "http://env" {
		t.Fatalf("flag should override env for interval, env should apply elsewhere: %+v", c)
	}
}

func TestInvalidValuesAreRejected(t *testing.T) {
	base := map[string]string{"VAULT_TOKEN": "t", "BIFROST_ADMIN_PASSWORD": "p"}
	for name, args := range map[string][]string{
		"negative interval": {"-interval", "-1s"},
		"zero retries":      {"-max-retries", "0"},
		"unknown flag":      {"-nope"},
	} {
		if _, err := parseConfig(args, envFrom(base), noFiles); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
}
