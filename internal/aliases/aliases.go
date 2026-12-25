// Package aliases holds the model-alias table for the data plane.
//
// Aliases let clients address a real upstream model by a short stable
// name; a tiered alias ("fast" / "ultrafast") additionally injects the
// root-level "service_tier" field, which a capable upstream gateway
// normalizes / forwards for accelerated processing. Since v0.2.0 the
// table is loaded from an optional strict-schema JSON file (see
// testdata/aliases.example.json); no aliases file means aliasing is disabled
// (direct model names pass through untouched, /v1/models is not
// augmented). Metering attributes the request to the ALIAS name, and
// pricing always looks up the explicit alias entry in the price table
// (tier surcharges are pre-computed operator configuration — the proxy
// never multiplies prices by a tier factor).
package aliases

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/mfreceiver/gpt-quota/internal/prices"
)

// Entry is one alias mapping: Alias → upstream Model, plus the
// service_tier to inject ("" / "fast" / "ultrafast").
type Entry struct {
	Alias string `json:"alias"`
	Model string `json:"model"`
	Tier  string `json:"tier"`
}

// validTier lists the allowed service_tier values.
var validTier = map[string]bool{"": true, "fast": true, "ultrafast": true}

// Table is the ordered alias list. A nil *Table means aliasing is
// disabled; all methods are nil-safe. The entry slice is unexported so
// callers cannot mutate the loaded configuration — use All() for a
// copy.
type Table struct {
	entries []Entry
}

// hashVersion domains the canonical form so schema changes cannot
// collide with old fingerprints.
const hashVersion = "gptquota.aliases.v1"

// Load reads the alias table from an optional strict-schema JSON file:
//
//	{"aliases":[{"alias":"example-alias-delta","model":"example-model-7-delta","tier":""}]}
//
// An empty path returns (nil, nil): aliasing disabled. A given path
// must yield a readable, valid document (a zero-byte file, {}, null or
// a structurally invalid document is a startup failure); a valid EMPTY
// list is accepted and NORMALIZED to nil, so every consumer's
// "table != nil" check treats `{"aliases":[]}` exactly like no file at
// all (byte-for-byte passthrough, no /v1/models augmentation).
//
// Strictness (shared decoder with the price loader): duplicate keys
// anywhere, case-mangled keys ("ALIASES", "Alias"), unknown keys and
// trailing data after the document are all rejected — encoding/json's
// case-insensitive struct matching must never silently accept them.
func Load(path string) (*Table, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("-aliases %s: cannot read: %v", path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("-aliases %s: file is empty", path)
	}
	top, err := prices.StrictObject(data, "aliases json", map[string]bool{"aliases": true})
	if err != nil {
		return nil, fmt.Errorf("-aliases %s: %v", path, err)
	}
	listRaw, ok := top["aliases"]
	if !ok {
		return nil, fmt.Errorf("-aliases %s: missing \"aliases\" array", path)
	}
	raws, err := strictArray(listRaw, "aliases json")
	if err != nil {
		return nil, fmt.Errorf("-aliases %s: %v", path, err)
	}
	entryKeys := map[string]bool{"alias": true, "model": true, "tier": true}
	t := &Table{entries: make([]Entry, 0, len(raws))}
	byAlias := map[string]bool{}
	for i, r := range raws {
		obj, err := prices.StrictObject(r, fmt.Sprintf("aliases json entry %d", i), entryKeys)
		if err != nil {
			return nil, fmt.Errorf("-aliases %s: aliases[%d]: %v", path, i, err)
		}
		if len(obj) != len(entryKeys) {
			return nil, fmt.Errorf("-aliases %s: aliases[%d]: entry must have exactly the keys alias, model, tier", path, i)
		}
		var e Entry
		var ok bool
		if e.Alias, ok = decodeString(obj["alias"]); !ok {
			return nil, fmt.Errorf("-aliases %s: aliases[%d]: alias must be a non-null string", path, i)
		}
		if e.Model, ok = decodeString(obj["model"]); !ok {
			return nil, fmt.Errorf("-aliases %s: aliases[%d]: model must be a non-null string", path, i)
		}
		if e.Tier, ok = decodeString(obj["tier"]); !ok {
			return nil, fmt.Errorf("-aliases %s: aliases[%d]: tier must be a non-null string", path, i)
		}
		if !validTier[e.Tier] {
			return nil, fmt.Errorf("-aliases %s: aliases[%d]: tier %q must be \"\", \"fast\" or \"ultrafast\"", path, i, e.Tier)
		}
		if !validName(e.Alias) || !validName(e.Model) {
			return nil, fmt.Errorf("-aliases %s: aliases[%d]: alias and model must be non-empty names without whitespace padding or control characters", path, i)
		}
		if byAlias[e.Alias] {
			return nil, fmt.Errorf("-aliases %s: duplicate alias %q", path, e.Alias)
		}
		byAlias[e.Alias] = true
		t.entries = append(t.entries, e)
	}
	for _, e := range t.entries {
		if e.Alias == e.Model {
			return nil, fmt.Errorf("-aliases %s: alias %q points to itself", path, e.Alias)
		}
		if byAlias[e.Model] {
			return nil, fmt.Errorf("-aliases %s: alias %q targets another alias %q (chaining is not allowed)", path, e.Alias, e.Model)
		}
	}
	if len(t.entries) == 0 {
		// B1: a valid empty list disables aliasing — normalize to nil
		// so every consumer's nil check agrees with "disabled".
		return nil, nil
	}
	return t, nil
}

// strictArray decodes one JSON array with duplicate/trailing strictness
// matching StrictObject: nothing may follow the closing bracket.
func strictArray(data []byte, what string) ([]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("%s: invalid JSON: %v", what, err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return nil, fmt.Errorf("%s: not a JSON array", what)
	}
	var out []json.RawMessage
	for dec.More() {
		var r json.RawMessage
		if err := dec.Decode(&r); err != nil {
			return nil, fmt.Errorf("%s: invalid JSON: %v", what, err)
		}
		out = append(out, r)
	}
	if _, err := dec.Token(); err != nil { // closing ']'
		return nil, fmt.Errorf("%s: invalid JSON: %v", what, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("%s: trailing data after array", what)
	}
	return out, nil
}

// decodeString decodes one raw JSON value as a non-null JSON string.
func decodeString(raw []byte) (string, bool) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || t[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(t, &s); err != nil {
		return "", false
	}
	return s, true
}

// validName reports whether s is an acceptable alias/model name:
// non-empty, no surrounding/only whitespace, no control characters
// (NUL, newlines, …) — control characters would corrupt the
// NUL-separated canonical hash encoding.
func validName(s string) bool {
	if s == "" || s != strings.TrimSpace(s) {
		return false
	}
	for _, r := range s {
		// 0x00–0x1F: C0; 0x7F: DEL; 0x80–0x9F: Unicode C1 controls —
		// all are control characters even though the C1 range is above
		// the ASCII DEL.
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) {
			return false
		}
	}
	return true
}

// CheckPrices verifies the combination invariant: every enabled alias
// has an explicit same-named entry in the price table (metering
// attributes to the alias, so a missing entry would silently price at
// the fallback). A nil table is trivially valid.
func (t *Table) CheckPrices(pt *prices.Table) error {
	if t == nil {
		return nil
	}
	for _, e := range t.entries {
		if _, ok := pt.Model(e.Alias); !ok {
			return fmt.Errorf("alias %q has no explicit entry in the price table", e.Alias)
		}
	}
	return nil
}

// Lookup returns the alias entry for an exact model-name match.
func (t *Table) Lookup(alias string) (Entry, bool) {
	if t == nil {
		return Entry{}, false
	}
	for _, e := range t.entries {
		if e.Alias == alias {
			return e, true
		}
	}
	return Entry{}, false
}

// All returns a copy of the full alias list in file (deterministic)
// order; callers own the slice.
func (t *Table) All() []Entry {
	if t == nil {
		return nil
	}
	out := make([]Entry, len(t.entries))
	copy(out, t.entries)
	return out
}

// Len returns the number of enabled aliases (0 when disabled).
func (t *Table) Len() int {
	if t == nil {
		return 0
	}
	return len(t.entries)
}

// CommonBareModels is the single shared "common models" whitelist: the
// bare upstream models surfaced in the price page main section AND kept
// by the /v1/models response filter (GET /v1/models drops upstream
// entries whose id is not in this list). Order is the price page's
// display order. Keeping the definition here means the data plane and
// the price page cannot drift apart.
var CommonBareModels = []string{
	"example-model-8-delta",
	"example-model-7-delta",
	"example-model-7-beta",
	"example-model-5-delta",
	"example-model-6-beta",
	"example-model-6-gamma",
	"example-model-5-alpha",
}

// commonModelSet caches the whitelist as a lookup set; the slice above
// is never mutated at runtime so the cache is permanent.
var commonModelSet = func() map[string]bool {
	m := make(map[string]bool, len(CommonBareModels))
	for _, n := range CommonBareModels {
		m[n] = true
	}
	return m
}()

// IsCommonModel reports whether id exactly matches a whitelisted
// common bare model.
func IsCommonModel(id string) bool { return commonModelSet[id] }

// SHA256 returns a stable fingerprint of the alias list (version
// domain + triples encoded in list order), 16 hex chars. Disabled and
// empty-but-valid tables share the same (empty) fingerprint.
func (t *Table) SHA256() string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\n", hashVersion)
	if t != nil {
		for _, e := range t.entries {
			fmt.Fprintf(h, "%s\x00%s\x00%s\n", e.Alias, e.Model, e.Tier)
		}
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}
