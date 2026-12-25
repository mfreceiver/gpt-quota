package aliases

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mfreceiver/gpt-quota/internal/prices"
)

// seedPath points at the fictional example alias table (testdata/aliases.example.json).
const seedPath = "../../testdata/aliases.example.json"

func loadSeedPrices(t *testing.T) *prices.Table {
	t.Helper()
	pt, err := prices.Load("../../testdata/prices.example.json")
	if err != nil {
		t.Fatal(err)
	}
	return pt
}

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "aliases.json")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const oneAlias = `{"aliases":[{"alias":"example-alias-delta","model":"example-model-7-delta","tier":""}]}`

func TestLoadEmptyPathDisables(t *testing.T) {
	tbl, err := Load("")
	if err != nil || tbl != nil {
		t.Errorf("Load(\"\") = %v, %v; want nil, nil", tbl, err)
	}
}

func TestLoadValidEmptyList(t *testing.T) {
	// B1: a valid empty list is normalized to nil — aliasing disabled.
	tbl, err := Load(writeTemp(t, `{"aliases":[]}`))
	if err != nil || tbl != nil {
		t.Errorf("empty list = %v, %v; want nil, nil (normalized to disabled)", tbl, err)
	}
}

func TestLoadMatrix(t *testing.T) {
	bad := map[string]string{
		"missing file":         "",
		"zero bytes":           "",
		"empty object":         `{}`,
		"null document":        `null`,
		"array document":       `[]`,
		"bad json":             `{"aliases":[`,
		"aliases not array":    `{"aliases":{}}`,
		"aliases null":         `{"aliases":null}`,
		"unknown top key":      `{"aliases":[],"x":1}`,
		"entry missing tier":   `{"aliases":[{"alias":"a","model":"m"}]}`,
		"entry missing model":  `{"aliases":[{"alias":"a","tier":""}]}`,
		"entry missing alias":  `{"aliases":[{"model":"m","tier":""}]}`,
		"entry null field":     `{"aliases":[{"alias":"a","model":"m","tier":null}]}`,
		"entry extra key":      `{"aliases":[{"alias":"a","model":"m","tier":"","x":1}]}`,
		"entry not object":     `{"aliases":["a"]}`,
		"bad tier":             `{"aliases":[{"alias":"a","model":"m","tier":"slow"}]}`,
		"tier fast wrong case": `{"aliases":[{"alias":"a","model":"m","tier":"FAST"}]}`,
		"empty alias":          `{"aliases":[{"alias":"","model":"m","tier":""}]}`,
		"empty model":          `{"aliases":[{"alias":"a","model":"","tier":""}]}`,
		"duplicate alias":      `{"aliases":[{"alias":"a","model":"m1","tier":""},{"alias":"a","model":"m2","tier":""}]}`,
		"self reference":       `{"aliases":[{"alias":"a","model":"a","tier":""}]}`,
		"chain to other alias": `{"aliases":[{"alias":"a","model":"b","tier":""},{"alias":"b","model":"m","tier":""}]}`,
		// M2: exact keys only — case-mangled and duplicate keys must
		// not ride in on encoding/json's lenient struct matching.
		"top key wrong case":    `{"ALIASES":[]}`,
		"duplicate top key":     `{"aliases":[],"aliases":[]}`,
		"entry key wrong case":  `{"aliases":[{"Alias":"a","model":"m","tier":""}]}`,
		"duplicate entry tier":  `{"aliases":[{"alias":"a","model":"m","tier":"","tier":"fast"}]}`,
		"duplicate entry model": `{"aliases":[{"alias":"a","model":"m","model":"m2","tier":""}]}`,
		"trailing data":         `{"aliases":[]} ]`,
		"trailing object":       `{"aliases":[]}}`,
		// control characters in names (hash-encoding safety)
		"alias newline":        `{"aliases":[{"alias":"a\nb","model":"m","tier":""}]}`,
		"alias nul":            `{"aliases":[{"alias":"a\u0000b","model":"m","tier":""}]}`,
		"model newline":        `{"aliases":[{"alias":"a","model":"m\nx","tier":""}]}`,
		"alias whitespace pad": `{"aliases":[{"alias":" a","model":"m","tier":""}]}`,
		"alias C1 U+0085":      `{"aliases":[{"alias":"a\u0085b","model":"m","tier":""}]}`,
	}
	for name, doc := range bad {
		t.Run(name, func(t *testing.T) {
			if name == "missing file" {
				if _, err := Load(filepath.Join(t.TempDir(), "nope.json")); err == nil {
					t.Fatal("missing file unexpectedly loaded")
				}
				return
			}
			if name == "zero bytes" {
				p := filepath.Join(t.TempDir(), "aliases.json")
				os.WriteFile(p, nil, 0o600) //nolint:errcheck
				if _, err := Load(p); err == nil {
					t.Fatal("zero-byte file unexpectedly loaded")
				}
				return
			}
			if _, err := Load(writeTemp(t, doc)); err == nil {
				t.Fatalf("%s unexpectedly loaded", name)
			}
		})
	}
}

func TestLoadSeed(t *testing.T) {
	tbl, err := Load(seedPath)
	if err != nil {
		t.Fatal(err)
	}
	if tbl.Len() != 9 {
		t.Fatalf("seed aliases = %d, want 9", tbl.Len())
	}
	first := tbl.All()[0]
	if first.Alias != "example-alias-delta" || first.Model != "example-model-8-delta" || first.Tier != "" {
		t.Errorf("first entry = %+v", first)
	}
	// multiple aliases may point at the same real model
	tbl2, _ := Load(writeTemp(t, `{"aliases":[{"alias":"a","model":"m","tier":""},{"alias":"b","model":"m","tier":""}]}`))
	if tbl2.Len() != 2 {
		t.Error("two aliases to one model must be allowed")
	}
}

func TestCheckPrices(t *testing.T) {
	pt := loadSeedPrices(t)
	tbl, err := Load(seedPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := tbl.CheckPrices(pt); err != nil {
		t.Errorf("seed combo check failed: %v", err)
	}
	var nilTbl *Table
	if err := nilTbl.CheckPrices(pt); err != nil {
		t.Error("nil table must be trivially valid")
	}
	bad, _ := Load(writeTemp(t, oneAlias))
	bad.entries[0].Alias = "not-in-prices"
	if err := bad.CheckPrices(pt); err == nil || !strings.Contains(err.Error(), "not-in-prices") {
		t.Errorf("CheckPrices = %v, want missing-entry error", err)
	}
}

func TestLookupAllNilSafe(t *testing.T) {
	var tbl *Table
	if _, ok := tbl.Lookup("example-alias-delta"); ok {
		t.Error("nil table lookup must miss")
	}
	if tbl.All() != nil {
		t.Error("nil table All must be nil")
	}
	if tbl.Len() != 0 {
		t.Error("nil table Len must be 0")
	}
}

func TestSHA256(t *testing.T) {
	tbl, err := Load(seedPath)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := tbl.SHA256(), tbl.SHA256(); a != b || len(a) != 16 {
		t.Fatalf("SHA256 unstable or wrong length: %q %q", a, b)
	}
	// disabled and valid-empty share the empty fingerprint
	var nilTbl *Table
	empty, err := Load(writeTemp(t, `{"aliases":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if nilTbl.SHA256() != empty.SHA256() {
		t.Error("nil and empty-list fingerprints must match")
	}
	// list order matters (per-list encoding)
	a1, _ := Load(writeTemp(t, `{"aliases":[{"alias":"a","model":"m","tier":""},{"alias":"b","model":"m","tier":"fast"}]}`))
	a2, _ := Load(writeTemp(t, `{"aliases":[{"alias":"b","model":"m","tier":"fast"},{"alias":"a","model":"m","tier":""}]}`))
	if a1.SHA256() == a2.SHA256() {
		t.Error("fingerprint must encode list order")
	}
	// same entries in same order → same fingerprint regardless of file
	a3, _ := Load(writeTemp(t, `{"aliases":[{"alias":"a","model":"m","tier":""},{"alias":"b","model":"m","tier":"fast"}]}`))
	if a1.SHA256() != a3.SHA256() {
		t.Error("fingerprint must be content-determined")
	}
}
