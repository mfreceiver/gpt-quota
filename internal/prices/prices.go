// Package prices holds the per-model price table used for metering, in
// micro-USD per million tokens (µUSD/Mtok). Since v0.2.0 the table has
// no built-in default: it MUST be loaded from a strict-schema JSON file
// (see testdata/prices.example.json for a fictional example table).
package prices

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"sort"
	"strings"
)

// ModelPrice is one model's price in µUSD per million tokens.
type ModelPrice struct {
	InMicro     int64 `json:"in_micro"`
	CachedMicro int64 `json:"cached_micro"`
	OutMicro    int64 `json:"out_micro"`
}

// Table is the loaded price table. The fields are unexported so
// callers cannot mutate the loaded configuration; use the accessors
// (Fallback, Model, Len, Snapshot, PriceFor). Fallback is the entry
// applied (with a warning log) to unknown models; it must name an
// entry of models with a non-zero price (enforced by Load).
//
// Wire format (strict: exactly these keys, no duplicates, integers):
//
//	{"fallback_model":"example-model-4-gamma",
//	 "models":{"<name>":{"in_micro":..,"cached_micro":..,"out_micro":..}}}
type Table struct {
	fallback string
	models   map[string]ModelPrice
}

// Fallback returns the configured fallback model name.
func (t *Table) Fallback() string { return t.fallback }

// Len returns the number of models in the table.
func (t *Table) Len() int { return len(t.models) }

// Model returns the explicit price entry for one model name.
func (t *Table) Model(name string) (ModelPrice, bool) {
	p, ok := t.models[name]
	return p, ok
}

// Snapshot returns a mutable copy of the full table (callers own it).
func (t *Table) Snapshot() map[string]ModelPrice {
	out := make(map[string]ModelPrice, len(t.models))
	for n, p := range t.models {
		out[n] = p
	}
	return out
}

// hashVersion domains the canonical form so schema changes cannot
// collide with old fingerprints.
const hashVersion = "gptquota.prices.v1"

// Load reads and validates the price table file. The path is mandatory
// since v0.2.0; every failure is fatal with a message naming the file
// and the offending field (never echoing file contents).
func Load(path string) (*Table, error) {
	if path == "" {
		return nil, fmt.Errorf("-prices is required: no price table file given")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("-prices %s: cannot read: %v", path, err)
	}
	t, err := parse(data)
	if err != nil {
		return nil, fmt.Errorf("-prices %s: %v", path, err)
	}
	return t, nil
}

// parse strict-decodes and validates a price table JSON document.
func parse(data []byte) (*Table, error) {
	top, err := StrictObject(data, "prices json", map[string]bool{"fallback_model": true, "models": true})
	if err != nil {
		return nil, err
	}
	fbRaw, ok := top["fallback_model"]
	if !ok {
		return nil, fmt.Errorf("prices json: missing key fallback_model")
	}
	var fallback string
	if err := json.Unmarshal(fbRaw, &fallback); err != nil {
		return nil, fmt.Errorf("prices json: fallback_model must be a string")
	}
	if !validName(fallback) {
		return nil, fmt.Errorf("prices json: fallback_model is not a valid model name")
	}
	modelsRaw, ok := top["models"]
	if !ok {
		return nil, fmt.Errorf("prices json: missing key models")
	}
	if string(bytes.TrimSpace(modelsRaw)) == "null" {
		return nil, fmt.Errorf("prices json: models is null")
	}
	obj, err := StrictObject(modelsRaw, "models", nil)
	if err != nil {
		return nil, fmt.Errorf("prices json: models: %v", err)
	}
	if len(obj) == 0 {
		return nil, fmt.Errorf("prices json: models table is empty")
	}
	models := make(map[string]ModelPrice, len(obj))
	for name, raw := range obj {
		if !validName(name) {
			return nil, fmt.Errorf("prices json: models: invalid model name")
		}
		p, err := parsePrice(raw, name)
		if err != nil {
			return nil, fmt.Errorf("prices json: models[%s]: %v", name, err)
		}
		models[name] = p
	}
	fb, ok := models[fallback]
	if !ok {
		return nil, fmt.Errorf("prices json: fallback_model %q is not listed in models", fallback)
	}
	if fb.InMicro == 0 && fb.CachedMicro == 0 && fb.OutMicro == 0 {
		return nil, fmt.Errorf("prices json: fallback_model %q has an all-zero price (unknown models would be silently free)", fallback)
	}
	return &Table{fallback: fallback, models: models}, nil
}

// priceKeys are the exactly-required keys of one model entry.
var priceKeys = map[string]bool{"in_micro": true, "cached_micro": true, "out_micro": true}

func parsePrice(raw []byte, name string) (ModelPrice, error) {
	var p ModelPrice
	obj, err := StrictObject(raw, "entry", priceKeys)
	if err != nil {
		return p, err
	}
	for _, k := range []string{"in_micro", "cached_micro", "out_micro"} {
		v, err := parseInt64(obj[k], k)
		if err != nil {
			return p, err
		}
		switch k {
		case "in_micro":
			p.InMicro = v
		case "cached_micro":
			p.CachedMicro = v
		case "out_micro":
			p.OutMicro = v
		}
	}
	return p, nil
}

// parseInt64 decodes one raw JSON value as a plain int64. Floats,
// exponents, null, quoted strings and over-sized integers are all
// rejected. (A leading-byte check is required because encoding/json
// happily unmarshals a JSON string like "123" into json.Number.)
func parseInt64(raw []byte, field string) (int64, error) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || (t[0] != '-' && (t[0] < '0' || t[0] > '9')) {
		if string(t) == "null" {
			return 0, fmt.Errorf("%s is null", field)
		}
		return 0, fmt.Errorf("%s is not a number", field)
	}
	var n json.Number
	if err := json.Unmarshal(t, &n); err != nil {
		return 0, fmt.Errorf("%s is not a number", field)
	}
	if strings.ContainsAny(n.String(), ".eE") {
		return 0, fmt.Errorf("%s is not an integer", field)
	}
	v, err := n.Int64()
	if err != nil {
		return 0, fmt.Errorf("%s is not a valid int64", field)
	}
	if v < 0 {
		return 0, fmt.Errorf("%s is negative", field)
	}
	return v, nil
}

// validName reports whether s is an acceptable model/table key:
// non-empty, no surrounding/only whitespace, no control characters.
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

// StrictObject decodes one JSON object, rejecting duplicate keys,
// unknown keys (when allow is non-nil, in which case it is the exact
// allowed set) and ANY trailing data after the closing brace (a lone
// `]`, `}` or garbage token must not be silently accepted). The value
// decode keeps json.Number semantics only at the leaves; nested values
// are passed as RawMessage. Exported so the aliases loader shares the
// same strictness.
func StrictObject(data []byte, what string, allow map[string]bool) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("%s: invalid JSON: %v", what, err)
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, fmt.Errorf("%s: not a JSON object", what)
	}
	obj := map[string]json.RawMessage{}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("%s: invalid JSON: %v", what, err)
		}
		key, ok := kt.(string)
		if !ok {
			return nil, fmt.Errorf("%s: invalid JSON: object key is not a string", what)
		}
		if allow != nil && !allow[key] {
			return nil, fmt.Errorf("%s: unknown key %q", what, key)
		}
		if _, dup := obj[key]; dup {
			return nil, fmt.Errorf("%s: duplicate key %q", what, key)
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, fmt.Errorf("%s: key %q: invalid JSON value: %v", what, key, err)
		}
		obj[key] = raw
	}
	if _, err := dec.Token(); err != nil { // closing '}'
		return nil, fmt.Errorf("%s: invalid JSON: %v", what, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("%s: trailing data after object", what)
	}
	return obj, nil
}

// PriceFor returns the price for a model; unknown models fall back to
// the configured fallback model's price with a warning log.
func (t *Table) PriceFor(model string) ModelPrice {
	if p, ok := t.models[model]; ok {
		return p
	}
	if p, ok := t.models[t.fallback]; ok {
		log.Printf("prices: unknown model %q, using %s fallback price", model, t.fallback)
		return p
	}
	return ModelPrice{}
}

// SHA256 returns a stable hash of the table contents (version domain +
// fallback_model + all entries sorted by name, all three buckets),
// suitable for inclusion in responses to identify the pricing in
// effect. 16 hex chars.
func (t *Table) SHA256() string {
	names := make([]string, 0, len(t.models))
	for n := range t.models {
		names = append(names, n)
	}
	sort.Strings(names)
	h := sha256.New()
	fmt.Fprintf(h, "%s\nfallback=%s\n", hashVersion, t.fallback)
	for _, n := range names {
		p := t.models[n]
		fmt.Fprintf(h, "%s:%d/%d/%d\n", n, p.InMicro, p.CachedMicro, p.OutMicro)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// CostMicroUSD computes the metered cost of one request in micro-USD.
// Upstream semantics: cached_tokens is a subset of prompt_tokens, so the
// non-cached prompt part is billed at the full input price and the
// cached part at the (cheaper) cached price — never both.
func CostMicroUSD(p ModelPrice, prompt, cached, completion int64) int64 {
	if cached > prompt { // defensive clamp for malformed upstream data
		cached = prompt
	}
	if cached < 0 {
		cached = 0
	}
	return (prompt-cached)*p.InMicro/1e6 + cached*p.CachedMicro/1e6 + completion*p.OutMicro/1e6
}
