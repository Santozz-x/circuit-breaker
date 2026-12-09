package policy

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	destA = "EtL26XkcPoTDtACgA7BYABFXqumUY2eLtxFQSScZDMTM"
	destB = "ad1sdX3pk2Nke8frtqNnjVofpJhqrW2iZcMMZyph6dw"
)

const yamlBase = `
schema_version: 1
name: test
version: 1
limits:
  per_operation_usd: "50"
  daily_usd: "200"
assets: [SOL, USDC]
destinations: [` + destA + `, ` + destB + `]
data:
  max_age_seconds: 60
  max_future_skew_seconds: 5
authorization:
  validity_seconds: 120
`

func mustPolicy(t *testing.T, y string) *Policy {
	t.Helper()
	p, err := Parse([]byte(y))
	if err != nil {
		t.Fatalf("invalid test policy: %v", err)
	}
	return p
}

func TestRepoExampleLoads(t *testing.T) {
	p, err := LoadFile("../../config/policy.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "demo" || len(p.Hash()) != 64 {
		t.Fatalf("%+v", p)
	}
}

func TestInvalidPolicyFailsAtStartup(t *testing.T) {
	r := strings.NewReplacer
	cases := map[string]string{
		"unknown field":        yamlBase + "extra: 1\n",
		"duplicate key":        yamlBase + "name: other\n",
		"two documents":        yamlBase + "---\nname: x\n",
		"schema version":       r("schema_version: 1", "schema_version: 2").Replace(yamlBase),
		"bad name":             r("name: test", "name: Bad Name").Replace(yamlBase),
		"version zero":         r("version: 1\nlimits", "version: 0\nlimits").Replace(yamlBase),
		"zero limit":           r(`per_operation_usd: "50"`, `per_operation_usd: "0"`).Replace(yamlBase),
		"text limit":           r(`per_operation_usd: "50"`, `per_operation_usd: "abc"`).Replace(yamlBase),
		"scientific limit":     r(`per_operation_usd: "50"`, `per_operation_usd: "1e3"`).Replace(yamlBase),
		"negative limit":       r(`per_operation_usd: "50"`, `per_operation_usd: "-5"`).Replace(yamlBase),
		"7 decimal limit":      r(`per_operation_usd: "50"`, `per_operation_usd: "1.1234567"`).Replace(yamlBase),
		"empty limit":          r(`per_operation_usd: "50"`, `per_operation_usd: ""`).Replace(yamlBase),
		"daily lower":          r(`daily_usd: "200"`, `daily_usd: "49.99"`).Replace(yamlBase),
		"empty assets":         r("assets: [SOL, USDC]", "assets: []").Replace(yamlBase),
		"lowercase asset":      r("assets: [SOL, USDC]", "assets: [sol]").Replace(yamlBase),
		"repeated asset":       r("assets: [SOL, USDC]", "assets: [SOL, SOL]").Replace(yamlBase),
		"invalid destination":  r(destA, "notbase58!").Replace(yamlBase),
		"repeated destination": r(destB, destA).Replace(yamlBase),
		"empty destinations":   r("destinations: ["+destA+", "+destB+"]", "destinations: []").Replace(yamlBase),
		"zero age":             r("max_age_seconds: 60", "max_age_seconds: 0").Replace(yamlBase),
		"huge age":             r("max_age_seconds: 60", "max_age_seconds: 3601").Replace(yamlBase),
		"negative skew":        r("max_future_skew_seconds: 5", "max_future_skew_seconds: -1").Replace(yamlBase),
		"zero validity":        r("validity_seconds: 120", "validity_seconds: 0").Replace(yamlBase),
		"broken yaml":          "a: [",
		"empty":                "",
	}
	for name, y := range cases {
		if _, err := Parse([]byte(y)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: expected ErrInvalid, got %v", name, err)
		}
	}
}

func TestMissingAndLargeFile(t *testing.T) {
	if _, err := LoadFile(filepath.Join(t.TempDir(), "does-not-exist.yaml")); !errors.Is(err, ErrInvalid) {
		t.Errorf("missing: %v", err)
	}
	big := filepath.Join(t.TempDir(), "large.yaml")
	if err := os.WriteFile(big, []byte("#"+strings.Repeat("x", 70<<10)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFile(big); !errors.Is(err, ErrInvalid) {
		t.Errorf("large: %v", err)
	}
}

func TestHashStableAcrossFormattingAndOrder(t *testing.T) {
	base := mustPolicy(t, yamlBase).Hash()
	same := map[string]string{
		"comment":    "# comment\n" + yamlBase,
		"list order": strings.NewReplacer("[SOL, USDC]", "[USDC, SOL]", destA+", "+destB, destB+", "+destA).Replace(yamlBase),
		"limit 50.0": strings.Replace(yamlBase, `"50"`, `"50.000000"`, 1),
		"list style": strings.Replace(yamlBase, "assets: [SOL, USDC]", "assets:\n  - SOL\n  - USDC", 1),
	}
	for name, y := range same {
		if got := mustPolicy(t, y).Hash(); got != base {
			t.Errorf("%s: hash changed without changing the meaning", name)
		}
	}
}

func TestHashChangesWithAnyValueThatDecides(t *testing.T) {
	base := mustPolicy(t, yamlBase).Hash()
	changes := map[string]string{
		"name":        strings.Replace(yamlBase, "name: test", "name: other", 1),
		"version":     strings.Replace(yamlBase, "version: 1\nlimits", "version: 2\nlimits", 1),
		"per op":      strings.Replace(yamlBase, `"50"`, `"51"`, 1),
		"daily":       strings.Replace(yamlBase, `"200"`, `"201"`, 1),
		"asset":       strings.Replace(yamlBase, "[SOL, USDC]", "[SOL]", 1),
		"destination": strings.Replace(yamlBase, destB, "11111111111111111111111111111111", 1),
		"age":         strings.Replace(yamlBase, "max_age_seconds: 60", "max_age_seconds: 61", 1),
		"skew":        strings.Replace(yamlBase, "max_future_skew_seconds: 5", "max_future_skew_seconds: 6", 1),
		"validity":    strings.Replace(yamlBase, "validity_seconds: 120", "validity_seconds: 121", 1),
	}
	seen := map[string]string{base: "base"}
	for name, y := range changes {
		h := mustPolicy(t, y).Hash()
		if prev, dup := seen[h]; dup {
			t.Errorf("%s: same hash as %s", name, prev)
		}
		seen[h] = name
	}
}

func TestUnquotedLimitDecidesByValue(t *testing.T) {
	// An unquoted 50 is a YAML number; it must either be accepted as "50" or refused, never become another value.
	y := strings.Replace(yamlBase, `"50"`, `50`, 1)
	p, err := Parse([]byte(y))
	if err != nil {
		return
	}
	if p.Limits.PerOperationUSD != "50" {
		t.Fatalf("limit became %q", p.Limits.PerOperationUSD)
	}
}
