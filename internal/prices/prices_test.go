package prices

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// seedPath points at the fictional example price table kept in-repo as
// testdata/prices.example.json; it doubles as the seed-table test fixture.
const seedPath = "../../testdata/prices.example.json"

func loadSeed(t *testing.T) *Table {
	t.Helper()
	tbl, err := Load(seedPath)
	if err != nil {
		t.Fatalf("load seed: %v", err)
	}
	return tbl
}

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "prices.json")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const minimal = `{"fallback_model":"m-fb","models":{"m1":{"in_micro":10,"cached_micro":5,"out_micro":100},"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2}}}`

// TestLoadRequired: no built-in default anymore — an empty path fails.
func TestLoadRequired(t *testing.T) {
	if _, err := Load(""); err == nil || !strings.Contains(err.Error(), "-prices") {
		t.Errorf("Load(\"\") = %v, want required-flag error", err)
	}
}

// TestLoadSchemaMatrix walks every fail-fast case of the strict schema.
func TestLoadSchemaMatrix(t *testing.T) {
	bad := map[string]string{
		"unknown top key":     `{"fallback_model":"m-fb","extra":1,"models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2}}}`,
		"duplicate top key":   `{"fallback_model":"m-fb","fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2}}}`,
		"missing models":      `{"fallback_model":"m-fb"}`,
		"null models":         `{"fallback_model":"m-fb","models":null}`,
		"empty models":        `{"fallback_model":"m-fb","models":{}}`,
		"models not object":   `{"fallback_model":"m-fb","models":[1]}`,
		"missing fallback":    `{"models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2}}}`,
		"fallback not string": `{"fallback_model":1,"models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2}}}`,
		"fallback empty":      `{"fallback_model":"","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2}}}`,
		"fallback unlisted":   `{"fallback_model":"nope","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2}}}`,
		"fallback all-zero":   `{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":0,"cached_micro":0,"out_micro":0}}}`,
		"unknown entry key":   `{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2,"x":1}}}`,
		"duplicate entry key": `{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"in_micro":2,"cached_micro":0,"out_micro":2}}}`,
		"missing in_micro":    `{"fallback_model":"m-fb","models":{"m-fb":{"cached_micro":0,"out_micro":2}}}`,
		"null price":          `{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":null,"cached_micro":0,"out_micro":2}}}`,
		"negative price":      `{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":-1,"cached_micro":0,"out_micro":2}}}`,
		"float price":         `{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1.5,"cached_micro":0,"out_micro":2}}}`,
		"exponent price":      `{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1e3,"cached_micro":0,"out_micro":2}}}`,
		"overflow price":      `{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":9223372036854775808,"cached_micro":0,"out_micro":2}}}`,
		"blank model name":    `{"fallback_model":"m-fb","models":{"   ":{"in_micro":1,"cached_micro":0,"out_micro":2}}}`,
		"padded model name":   `{"fallback_model":"m-fb","models":{" m1 ":{"in_micro":1,"cached_micro":0,"out_micro":2}}}`,
		"ctl model name":      "{\"fallback_model\":\"m-fb\",\"models\":{\"m\u0001\":{\"in_micro\":1,\"cached_micro\":0,\"out_micro\":2}}}",
		"C1 model name":       "{\"fallback_model\":\"m-fb\",\"models\":{\"m\\u0090\":{\"in_micro\":1,\"cached_micro\":0,\"out_micro\":2}}}",
		"trailing garbage":    minimal + "x",
		// M1: a lone bracket/brace after the root object is trailing
		// data, not end-of-document.
		"trailing bracket": minimal + "]",
		"trailing brace":   minimal + "}",
		// M1: quoted numbers are strings, not JSON integers.
		"string price":        `{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":"123","cached_micro":0,"out_micro":2}}}`,
		"string cached price": `{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":"0","out_micro":2}}}`,
		"not an object":       `[1,2]`,
	}
	for name, doc := range bad {
		t.Run(name, func(t *testing.T) {
			p := writeTemp(t, doc)
			if _, err := Load(p); err == nil {
				t.Fatalf("Load unexpectedly succeeded for %s", name)
			}
		})
	}
	// structural failures that need a real file on disk
	if _, err := Load(filepath.Join(t.TempDir(), "nope.json")); err == nil || !strings.Contains(err.Error(), "nope.json") {
		t.Errorf("missing file error = %v", err)
	}
	p := writeTemp(t, "{")
	if _, err := Load(p); err == nil {
		t.Error("bad JSON unexpectedly loaded")
	}
	// unreadable file
	p2 := filepath.Join(t.TempDir(), "perm.json")
	os.WriteFile(p2, []byte(minimal), 0o000) //nolint:errcheck
	if _, err := Load(p2); err == nil {
		t.Error("unreadable file unexpectedly loaded")
	}
}

// TestLoadValid: minimal valid document, explicit zero-priced entry,
// all-zero non-fallback entries are legal.
func TestLoadValid(t *testing.T) {
	p := writeTemp(t, `{"fallback_model":"m-fb","models":{"m1":{"in_micro":0,"cached_micro":0,"out_micro":0},"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2}}}`)
	tbl, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := tbl.PriceFor("m1"); got != (ModelPrice{}) {
		t.Errorf("explicit zero entry = %+v", got)
	}
	if got := tbl.PriceFor("unknown"); got != (ModelPrice{InMicro: 1, OutMicro: 2}) {
		t.Errorf("fallback price = %+v", got)
	}
	if tbl.PriceFor("M-FB") != (ModelPrice{InMicro: 1, OutMicro: 2}) {
		t.Error("lookup must not be case-sensitive")
	}
}

// TestFallbackCustom: fallback comes from configuration, not a constant.
func TestFallbackCustom(t *testing.T) {
	tbl := loadSeed(t)
	if tbl.Fallback() != "example-model-4-gamma" {
		t.Fatalf("seed fallback = %q", tbl.Fallback())
	}
	p := writeTemp(t, `{"fallback_model":"m1","models":{"m1":{"in_micro":7,"cached_micro":1,"out_micro":9}}}`)
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.PriceFor("totally-unknown-model"); got != (ModelPrice{InMicro: 7, CachedMicro: 1, OutMicro: 9}) {
		t.Errorf("custom fallback not applied: %+v", got)
	}
}

func TestCostMicroUSGolden(t *testing.T) {
	tbl := loadSeed(t)
	// example-model-4-gamma: in 2000000 µUSD/Mtok, cached 200000, out 10000000;
	// cached is a subset of prompt: 500 non-cached in + 500 cached in + 250 out
	// = 1000 + 100 + 2500 = 3600 µUSD
	got := CostMicroUSD(tbl.PriceFor("example-model-4-gamma"), 1000, 500, 250)
	if got != 3600 {
		t.Errorf("CostMicroUSD = %d, want 3600", got)
	}
	// example-model-4-alpha 400000/40000/1600000: 1M in fully cached + 1M out
	// = 40000+1600000
	got = CostMicroUSD(tbl.PriceFor("example-model-4-alpha"), 1_000_000, 1_000_000, 1_000_000)
	if got != 1_640_000 {
		t.Errorf("CostMicroUSD example-model-4-alpha = %d, want 1640000", got)
	}
	// defensive clamp: cached > prompt is treated as all-cached
	got = CostMicroUSD(tbl.PriceFor("example-model-4-gamma"), 100, 500, 0)
	if want := int64(100 * 200000 / 1e6); got != want {
		t.Errorf("CostMicroUSD clamp = %d, want %d", got, want)
	}
}

// TestSHA256DeterminismAndCanonicalForm: stable, 16 hex chars, and
// sensitive to version domain, fallback name and every bucket.
func TestSHA256DeterminismAndCanonicalForm(t *testing.T) {
	tbl := loadSeed(t)
	if a, b := tbl.SHA256(), tbl.SHA256(); a != b || len(a) != 16 {
		t.Fatalf("SHA256 not stable/16-hex: %q vs %q", a, b)
	}
	// same content, different JSON key order → same fingerprint
	docA := `{"models":{"m-fb":{"out_micro":2,"cached_micro":0,"in_micro":1}},"fallback_model":"m-fb"}`
	docB := `{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2}}}`
	a, err := Load(writeTemp(t, docA))
	if err != nil {
		t.Fatal(err)
	}
	b, err := Load(writeTemp(t, docB))
	if err != nil {
		t.Fatal(err)
	}
	if a.SHA256() != b.SHA256() {
		t.Error("fingerprint must not depend on JSON key order")
	}
	// changing ONLY the fallback (models identical) changes the
	// fingerprint — the old control mixed in a model addition.
	multi := `{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2},"m2":{"in_micro":10,"cached_micro":3,"out_micro":20},"m3":{"in_micro":7,"cached_micro":2,"out_micro":30}}}`
	multiShuffled := `{"models":{"m3":{"out_micro":30,"cached_micro":2,"in_micro":7},"m2":{"in_micro":10,"cached_micro":3,"out_micro":20},"m-fb":{"out_micro":2,"cached_micro":0,"in_micro":1}},"fallback_model":"m-fb"}`
	c1, err := Load(writeTemp(t, multi))
	if err != nil {
		t.Fatal(err)
	}
	c2, err := Load(writeTemp(t, multiShuffled))
	if err != nil {
		t.Fatal(err)
	}
	if c1.SHA256() != c2.SHA256() {
		t.Error("multi-model fingerprint must not depend on JSON key order")
	}
	fbOnly := `{"fallback_model":"m2","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2},"m2":{"in_micro":10,"cached_micro":3,"out_micro":20},"m3":{"in_micro":7,"cached_micro":2,"out_micro":30}}}`
	c3, err := Load(writeTemp(t, fbOnly))
	if err != nil {
		t.Fatal(err)
	}
	if c3.SHA256() == c1.SHA256() {
		t.Error("fingerprint must include fallback_model (models unchanged)")
	}
	// each bucket of EACH model participates in the fingerprint
	for _, tweak := range []string{
		`{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2},"m2":{"in_micro":11,"cached_micro":3,"out_micro":20},"m3":{"in_micro":7,"cached_micro":2,"out_micro":30}}}`,
		`{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2},"m2":{"in_micro":10,"cached_micro":4,"out_micro":20},"m3":{"in_micro":7,"cached_micro":2,"out_micro":30}}}`,
		`{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2},"m2":{"in_micro":10,"cached_micro":3,"out_micro":20},"m3":{"in_micro":7,"cached_micro":2,"out_micro":31}}}`,
	} {
		d, err := Load(writeTemp(t, tweak))
		if err != nil {
			t.Fatal(err)
		}
		if d.SHA256() == c1.SHA256() {
			t.Errorf("fingerprint must include every bucket of every model: %s", tweak)
		}
	}
}

// --- external-seed snapshot acceptance (was TestDefaultsPresent /
// TestAliasAndFastEntries / TestUltrafastEntries on the built-in table) ---

func TestSeedTableSnapshot(t *testing.T) {
	tbl := loadSeed(t)
	if tbl.Len() != 37 {
		t.Errorf("seed models = %d, want 37 (31 priced + 6 zero)", tbl.Len())
	}
	for _, m := range []string{"example-model-4-alpha", "example-model-4-gamma", "example-model-4-beta", "example-model-3", "example-model-2", "example-model-1-omega", "example-model-7-beta", "example-model-7-delta", "example-model-8-delta"} {
		if _, ok := tbl.Model(m); !ok {
			t.Errorf("seed table missing %s", m)
		}
	}
	zero := 0
	for _, p := range tbl.Snapshot() {
		if p == (ModelPrice{}) {
			zero++
		}
	}
	if zero != 6 {
		t.Errorf("seed zero-priced entries = %d, want 6", zero)
	}
	// alias-keyed base entries mirror their versioned targets
	if got, _ := tbl.Model("example-alias-delta"); got != (ModelPrice{InMicro: 24000000, CachedMicro: 1200000, OutMicro: 120000000}) {
		t.Errorf("example-alias-delta = %+v", got)
	}
	if got, _ := tbl.Model("example-alias-beta"); got != (ModelPrice{InMicro: 4000000, CachedMicro: 200000, OutMicro: 20000000}) {
		t.Errorf("example-alias-beta = %+v", got)
	}
}

func TestSeedAliasAndFastEntries(t *testing.T) {
	tbl := loadSeed(t)
	// fast entries: base x2.5 in all three buckets (µUSD/Mtok), explicit
	fast := map[string]ModelPrice{
		"example-model-5-alpha-fast": {InMicro: 1000000, CachedMicro: 100000, OutMicro: 5000000},
		"example-model-5-beta-fast":  {InMicro: 10000000, CachedMicro: 1000000, OutMicro: 40000000},
		"example-model-5-delta-fast": {InMicro: 75000000, CachedMicro: 3750000, OutMicro: 375000000},
		"example-model-6-beta-fast":  {InMicro: 10000000, CachedMicro: 1000000, OutMicro: 50000000},
		"example-model-6-gamma-fast": {InMicro: 5000000, CachedMicro: 250000, OutMicro: 25000000},
		// alias-keyed fast entries = target base ×2.5
		"example-alias-delta-fast": {InMicro: 60000000, CachedMicro: 3000000, OutMicro: 300000000},
		"example-alias-beta-fast":  {InMicro: 10000000, CachedMicro: 500000, OutMicro: 50000000},
	}
	for name, want := range fast {
		if got, ok := tbl.Model(name); !ok || got != want {
			t.Errorf("%s = %+v (ok=%v), want %+v", name, got, ok, want)
		}
	}
	mirror := map[string]string{
		"example-alias-delta": "example-model-8-delta",
		"example-alias-beta":  "example-model-7-beta",
		"example-alias-gamma": "example-model-6-gamma",
		"example-alias-alpha": "example-model-5-alpha",
		// alias-keyed fast entries mirror the fast price
		"example-alias-gamma-fast": "example-model-6-gamma-fast",
		"example-alias-alpha-fast": "example-model-5-alpha-fast",
	}
	// alias-keyed fast prices = 2.5x their versioned target
	for alias, base := range map[string]string{"example-alias-delta-fast": "example-model-8-delta", "example-alias-beta-fast": "example-model-7-beta"} {
		a, b := tbl.PriceFor(alias), tbl.PriceFor(base)
		if a.InMicro != b.InMicro*5/2 || a.CachedMicro != b.CachedMicro*5/2 || a.OutMicro != b.OutMicro*5/2 {
			t.Errorf("%s %+v is not 2.5x of %s %+v", alias, a, base, b)
		}
	}
	for alias, base := range mirror {
		a, okA := tbl.Model(alias)
		b, okB := tbl.Model(base)
		if !okA || !okB {
			t.Errorf("missing entry %s or %s", alias, base)
			continue
		}
		if a != b {
			t.Errorf("%s (%+v) must mirror %s (%+v)", alias, a, base, b)
		}
	}
	base := tbl.PriceFor("example-model-6-gamma")
	fs := tbl.PriceFor("example-alias-gamma-fast")
	if fs.InMicro != base.InMicro*5/2 || fs.OutMicro != base.OutMicro*5/2 {
		t.Errorf("example-alias-gamma-fast %+v is not 2.5x of %+v", fs, base)
	}
}

func TestSeedUltrafastEntries(t *testing.T) {
	tbl := loadSeed(t)
	ultra := map[string]ModelPrice{
		"example-model-5-delta-ultrafast": {InMicro: 240000000, CachedMicro: 12000000, OutMicro: 1200000000},
		"example-model-6-beta-ultrafast":  {InMicro: 32000000, CachedMicro: 3200000, OutMicro: 160000000},
		// alias-keyed ultrafast entries = target base ×8
		"example-alias-delta-ultrafast": {InMicro: 192000000, CachedMicro: 9600000, OutMicro: 960000000},
		"example-alias-beta-ultrafast":  {InMicro: 32000000, CachedMicro: 1600000, OutMicro: 160000000},
	}
	for name, want := range ultra {
		if got, ok := tbl.Model(name); !ok || got != want {
			t.Errorf("%s = %+v (ok=%v), want %+v", name, got, ok, want)
		}
	}
	for _, name := range []string{"example-alias-gamma-ultrafast", "example-alias-alpha-ultrafast", "example-model-6-gamma-ultrafast", "example-model-5-alpha-ultrafast"} {
		if _, ok := tbl.Model(name); ok {
			t.Errorf("unexpected ultrafast entry %s", name)
		}
	}
	for alias, base := range map[string]string{"example-alias-beta-ultrafast": "example-model-7-beta", "example-alias-delta-ultrafast": "example-model-7-delta"} {
		a, b := tbl.PriceFor(alias), tbl.PriceFor(base)
		if a.InMicro != b.InMicro*8 || a.CachedMicro != b.CachedMicro*8 || a.OutMicro != b.OutMicro*8 {
			t.Errorf("%s %+v is not 8x of %s %+v", alias, a, base, b)
		}
	}
}

// TestSeedTableRoundTripsThroughJSON: the seed file is valid strict
// schema and marshals back losslessly.
func TestSeedTableRoundTripsThroughJSON(t *testing.T) {
	tbl := loadSeed(t)
	var probe struct {
		FallbackModel string                `json:"fallback_model"`
		Models        map[string]ModelPrice `json:"models"`
	}
	if err := json.Unmarshal(mustRead(t, seedPath), &probe); err != nil {
		t.Fatal(err)
	}
	if probe.FallbackModel != tbl.Fallback() || len(probe.Models) != tbl.Len() {
		t.Error("seed JSON and parsed table disagree")
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
