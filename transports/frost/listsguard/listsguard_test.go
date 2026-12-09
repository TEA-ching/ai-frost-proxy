// Package listsguard keeps vault-sync's copies of Bifrost's provider lists honest.
//
// vault-sync is a standalone module that does not import Bifrost, so it carries its own
// copy of schemas.StandardProviders and schemas.SupportedBaseProviders. If an upstream update
// changes them, these tests fail loudly instead of letting vault-sync send Bifrost provider
// names it would reject (the failure mode that was found only by syncing a real vault).
package listsguard

import (
	"os"
	"regexp"
	"slices"
	"sort"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

const desiredSource = "../../../companion/vault-sync/internal/desired/desired.go"

// literalsIn returns the string keys of the map literal assigned to `varName` in src.
func literalsIn(t *testing.T, src, varName string) []string {
	t.Helper()
	block := regexp.MustCompile(`(?s)var ` + varName + ` = map\[string\]bool\{(.*?)\n\}`).FindStringSubmatch(src)
	if block == nil {
		t.Fatalf("could not find the %s map in %s", varName, desiredSource)
	}
	var out []string
	for _, m := range regexp.MustCompile(`"([^"]+)":\s*true`).FindAllStringSubmatch(block[1], -1) {
		out = append(out, m[1])
	}
	sort.Strings(out)
	return out
}

func names(ps []schemas.ModelProvider) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = string(p)
	}
	sort.Strings(out)
	return out
}

func TestVaultSyncProviderListsMatchBifrost(t *testing.T) {
	raw, err := os.ReadFile(desiredSource)
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)

	for _, tc := range []struct {
		variable string
		want     []string
	}{
		{"standardProviders", names(schemas.StandardProviders)},
		{"supportedBaseTypes", names(schemas.SupportedBaseProviders)},
	} {
		got := literalsIn(t, src, tc.variable)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s in vault-sync is out of date with Bifrost.\n  vault-sync: %v\n  bifrost:    %v", tc.variable, got, tc.want)
		}
	}
}
