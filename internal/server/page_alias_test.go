package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mfreceiver/gpt-quota/internal/aliases"
	"github.com/mfreceiver/gpt-quota/internal/prices"
	"github.com/mfreceiver/gpt-quota/internal/store"
)

// newPageServer builds a server with explicit alias wiring (the shared
// setup() helper always injects the seed alias table).
func newPageServer(t *testing.T, withAliases bool) *httptest.Server {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		fmt.Fprint(w, whamPlusBody) //nolint:errcheck
	}))
	t.Cleanup(up.Close)
	dir := t.TempDir()
	authPath := filepath.Join(dir, "auth.json")
	os.WriteFile(authPath, []byte(`{"access_token":"at","account_id":"acct1"}`), 0o600) //nolint:errcheck
	st, err := store.Open(filepath.Join(dir, "m.db"), 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	opt := Options{Token: "sekrit", Prices: loadSeedPrices(t), Store: st,
		UpstreamBase: up.URL, Now: func() time.Time { return time.Unix(1789999000, 0) }}
	if withAliases {
		opt.Aliases = loadSeedAliases(t)
	}
	srv := httptest.NewServer(New(authPath, opt).Handler())
	t.Cleanup(srv.Close)
	return srv
}

func fetchPage(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	resp, err := jarClient(t).Get(srv.URL + "/?token=sekrit")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	return readAll(t, resp)
}

// TestPageIndexAliasesOn: with the seed alias table configured the
// price table shows the new 6.2 base models, alias rows carry the
// real-model mapping and tier badges.
func TestPageIndexAliasesOn(t *testing.T) {
	page := fetchPage(t, newPageServer(t, true))
	for _, want := range []string{
		"example-model-8-delta", "example-model-7-beta", "example-model-7-delta", // latest base models present
		"example-alias-delta", "example-alias-beta-fast", "example-alias-delta-ultrafast",
		"badge badge-fast", "badge badge-ultrafast",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing %q", want)
		}
	}
}

// TestPageIndexAliasesOff: with the alias table disabled no alias
// mapping rows or tier badges render — only plain catalogue entries
// (including the new 6.2 models), each with the "—" placeholder.
func TestPageIndexAliasesOff(t *testing.T) {
	page := fetchPage(t, newPageServer(t, false))
	if strings.Contains(page, `badge badge-fast`) || strings.Contains(page, `badge badge-ultrafast`) {
		t.Error("tier badges rendered with aliases disabled")
	}
	for _, want := range []string{"example-model-8-delta", "example-model-7-beta", "example-model-7-delta", "example-model-6-beta"} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing configured model %q", want)
		}
	}
	// alias-style keys may still show as plain entries if priced, but
	// never with a mapped real-model column value from the alias table.
	if strings.Contains(page, ">example-model-7-delta</td>") && strings.Contains(page, "实际模型") {
		// the 6.2 base entry renders with "—", not a mapping
		i := strings.Index(page, ">example-model-7-delta<")
		seg := page[i : i+400]
		if !strings.Contains(seg, "—") {
			t.Errorf("plain entry lacks '—' placeholder near example-model-7-delta: %s", seg)
		}
	}
}

// TestPriceRowsDedupKeyTargetTierPrice (M3'): the dedup key is
// (target, tier, price) — only the exact tiered mirror row
// (catalogue key target+"-"+tier at the alias's identical price) is
// hidden. The bare target row — even when it shares the fast alias's
// price — and unrelated same-price models always keep their rows.
func TestPriceRowsDedupKeyTargetTierPrice(t *testing.T) {
	const pricesDoc = `{"fallback_model":"m-fb","models":{` +
		`"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2},` +
		// alias-fast's price, shared by the mirror, the bare target AND
		// an unrelated model — price alone must never drive the dedup.
		`"alias-fast":{"in_micro":5000000,"cached_micro":500000,"out_micro":25000000},` +
		`"m-base":{"in_micro":5000000,"cached_micro":500000,"out_micro":25000000},` +
		`"m-base-fast":{"in_micro":5000000,"cached_micro":500000,"out_micro":25000000},` +
		`"example-model-5-beta-fast":{"in_micro":5000000,"cached_micro":500000,"out_micro":25000000}}}`
	const aliasesDoc = `{"aliases":[{"alias":"alias-fast","model":"m-base","tier":"fast"}]}`

	dir := t.TempDir()
	writeFile := func(name, content string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(content), 0o600) //nolint:errcheck
		return p
	}
	pt, err := prices.Load(writeFile("prices.json", pricesDoc))
	if err != nil {
		t.Fatal(err)
	}
	at, err := aliases.Load(writeFile("aliases.json", aliasesDoc))
	if err != nil {
		t.Fatal(err)
	}

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		fmt.Fprint(w, whamPlusBody) //nolint:errcheck
	}))
	t.Cleanup(up.Close)
	authPath := filepath.Join(dir, "auth.json")
	os.WriteFile(authPath, []byte(`{"access_token":"at","account_id":"acct1"}`), 0o600) //nolint:errcheck
	st, err := store.Open(filepath.Join(dir, "m.db"), 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	srv := httptest.NewServer(New(authPath, Options{Token: "sekrit", Prices: pt, Aliases: at, Store: st,
		UpstreamBase: up.URL, Now: func() time.Time { return time.Unix(1789999000, 0) }}).Handler())
	t.Cleanup(srv.Close)

	page := fetchPage(t, srv)
	// A model cell renders as <td class="name">NAME</td> (alias rows
	// append a badge span AFTER the name, so `NAME</td>` only matches
	// tag-less cells: own rows and mapping cells).
	counts := map[string]int{}
	for _, name := range []string{"alias-fast", "m-base", "m-base-fast", "example-model-5-beta-fast"} {
		counts[name] = strings.Count(page, name+"</td>")
	}
	if got := strings.Count(page, ">alias-fast "); got != 1 {
		t.Errorf("alias row appears %d times, want 1", got)
	}
	if counts["m-base"] != 2 {
		// 2 = the alias row's 实际模型 mapping cell + its OWN row; the
		// bare target must survive even though it shares the fast
		// alias's exact three-bucket price — the dedup key includes the
		// tier, and the bare row is a default-tier listing, not the
		// fast mirror.
		t.Errorf("bare target m-base appears %d times, want 2 (mapping cell + own row; must NOT be deduped by a same-price fast alias)", counts["m-base"])
	}
	if counts["m-base-fast"] != 0 {
		t.Errorf("tiered mirror m-base-fast appears %d times, want 0 (exact (target,tier,price) mirror is deduped)", counts["m-base-fast"])
	}
	if counts["example-model-5-beta-fast"] != 1 {
		t.Errorf("UNRELATED same-price model example-model-5-beta-fast appears %d times, want 1 (dedup must be scoped to the mirror)", counts["example-model-5-beta-fast"])
	}
}

// newDedupPage builds a page from explicit price/alias documents and
// returns its rendered HTML (shared by the dedup-key tests).
func newDedupPage(t *testing.T, pricesDoc, aliasesDoc string) string {
	t.Helper()
	dir := t.TempDir()
	writeFile := func(name, content string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(content), 0o600) //nolint:errcheck
		return p
	}
	pt, err := prices.Load(writeFile("prices.json", pricesDoc))
	if err != nil {
		t.Fatal(err)
	}
	at, err := aliases.Load(writeFile("aliases.json", aliasesDoc))
	if err != nil {
		t.Fatal(err)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		fmt.Fprint(w, whamPlusBody) //nolint:errcheck
	}))
	t.Cleanup(up.Close)
	authPath := filepath.Join(dir, "auth.json")
	os.WriteFile(authPath, []byte(`{"access_token":"at","account_id":"acct1"}`), 0o600) //nolint:errcheck
	st, err := store.Open(filepath.Join(dir, "m.db"), 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	srv := httptest.NewServer(New(authPath, Options{Token: "sekrit", Prices: pt, Aliases: at, Store: st,
		UpstreamBase: up.URL, Now: func() time.Time { return time.Unix(1789999000, 0) }}).Handler())
	t.Cleanup(srv.Close)
	return fetchPage(t, srv)
}

// TestPriceRowsMultiAliasSameTargetTier (P2 fix): two aliases may
// legitimately share a target+tier at DIFFERENT prices
// (quick-a → m/fast @P1, quick-b → m/fast @P2). Both catalogue mirrors
// (m-fast@P1, m-fast@P2) must be deduped against their own alias —
// a (target,tier)-keyed map with last-write-wins would keep only one
// alias's price and leak the other mirror depending on alias order.
func TestPriceRowsMultiAliasSameTargetTier(t *testing.T) {
	const pricesDoc = `{"fallback_model":"m-fb","models":{` +
		`"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2},` +
		`"m":{"in_micro":1000000,"cached_micro":100000,"out_micro":5000000},` +
		`"quick-a":{"in_micro":5000000,"cached_micro":500000,"out_micro":25000000},` +
		`"quick-b":{"in_micro":8000000,"cached_micro":800000,"out_micro":40000000},` +
		`"m-fast":{"in_micro":5000000,"cached_micro":500000,"out_micro":25000000}}}`
	// m-fast carries P1 in the catalogue; the P2 mirror is contributed
	// by quick-b's price via the tuple set (the key m-fast@P2 does not
	// exist as a catalogue entry, so only the P1 mirror can leak).
	const aliasesDoc = `{"aliases":[` +
		`{"alias":"quick-a","model":"m","tier":"fast"},` +
		`{"alias":"quick-b","model":"m","tier":"fast"}]}`
	page := newDedupPage(t, pricesDoc, aliasesDoc)
	if got := strings.Count(page, ">quick-a "); got != 1 {
		t.Errorf("alias row quick-a appears %d times, want 1", got)
	}
	if got := strings.Count(page, ">quick-b "); got != 1 {
		t.Errorf("alias row quick-b appears %d times, want 1", got)
	}
	if strings.Contains(page, "m-fast</td>") {
		t.Error("mirror m-fast@P1 leaked: it must dedupe against quick-a even though quick-b shares the target+tier at another price")
	}
	if !strings.Contains(page, "m</td>") && !strings.Contains(page, ">m</td>") {
		t.Error("bare target m must keep its own row")
	}
}

// TestPriceRowsMirrorAlsoAliasTarget (P2 fix): when the mirror key
// m-fast is itself the TARGET of another enabled alias (direct →
// m-fast), its row is a standing promise and must NOT be deduped away
// even though it exactly mirrors quick-a → m/fast at the same price.
func TestPriceRowsMirrorAlsoAliasTarget(t *testing.T) {
	const pricesDoc = `{"fallback_model":"m-fb","models":{` +
		`"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2},` +
		`"m":{"in_micro":1000000,"cached_micro":100000,"out_micro":5000000},` +
		`"m-fast":{"in_micro":5000000,"cached_micro":500000,"out_micro":25000000},` +
		`"quick-a":{"in_micro":5000000,"cached_micro":500000,"out_micro":25000000},` +
		`"direct":{"in_micro":5000000,"cached_micro":500000,"out_micro":25000000}}}`
	const aliasesDoc = `{"aliases":[` +
		`{"alias":"quick-a","model":"m","tier":"fast"},` +
		`{"alias":"direct","model":"m-fast","tier":""}]}`
	page := newDedupPage(t, pricesDoc, aliasesDoc)
	// Assert on m-fast's OWN row, not on any occurrence of the string:
	// "m-fast</td>" also matches direct's 实际模型 mapping cell, so a
	// bare-Contains assertion would still pass if the aliasTargets
	// guard were deleted and the own row wrongly deduped. The own row
	// is the FIRST column exactly `m-fast` followed by the "—" mapping
	// placeholder — a combination the mapping cell (which carries
	// "direct" in its first column) can never produce.
	if got := strings.Count(page, `>m-fast</td><td class="name">—</td>`); got != 1 {
		t.Errorf("m-fast's own row (first column m-fast + — placeholder) appears %d times, want 1: the target of alias direct must keep its row even though it exactly mirrors quick-a", got)
	}
	// Total occurrences of the m-fast cell text: own-row first column
	// + direct's mapping cell = exactly 2 — a third appearance (or a
	// drop to 1 by dedup) is a rendering regression.
	if got := strings.Count(page, ">m-fast</td>"); got != 2 {
		t.Errorf("m-fast cell appears %d times, want exactly 2 (own row + direct's mapping cell)", got)
	}
	if got := strings.Count(page, ">direct</td>"); got != 1 {
		t.Errorf("alias row direct appears %d times, want 1", got)
	}
}

// TestPriceRowsSeedSolFastScenario (M3'): the example seed has
// example-alias-beta-fast → example-model-7-beta (fast tier, 10M/500K/50M).
// The page must show the alias row example-alias-beta-fast AND the
// unrelated real rows example-model-5-beta-fast / example-model-6-beta-fast (neither's
// base is an alias target at the alias's price anymore); the bare
// target example-model-7-beta keeps its own row at its own price.
func TestPriceRowsSeedSolFastScenario(t *testing.T) {
	page := fetchPage(t, newPageServer(t, true))
	if got := strings.Count(page, ">example-alias-beta-fast "); got != 1 {
		t.Errorf("alias row example-alias-beta-fast appears %d times, want 1", got)
	}
	for _, name := range []string{"example-model-5-beta-fast</td>", "example-model-6-beta-fast</td>"} {
		if !strings.Contains(page, name) {
			t.Errorf("unrelated real row %s missing: seed alias and real models must coexist", name)
		}
	}
	if !strings.Contains(page, "example-model-7-beta</td>") {
		t.Error("bare target example-model-7-beta must keep its own row")
	}
}

// TestPriceRowsBareModelSplitAndOrder: with the seed table, bare
// models split by the 主区白名单 (declared order: example-model-7-delta,
// example-model-7-beta, example-model-5-delta, example-model-6-beta, example-model-6-gamma, example-model-5-alpha)
// and the folded 不常用 models section (default collapsed <details>,
// input price desc); the "New" badge appears only on example-model-8- bare
// rows, never on alias rows or folded rows, and tier badges render
// capitalized ("Fast"/"Ultrafast") while the CSS class stays lowercase.
func TestPriceRowsBareModelSplitAndOrder(t *testing.T) {
	page := fetchPage(t, newPageServer(t, true))
	if strings.Contains(page, "ZgotmplZ") {
		t.Error("template escaping regression: ZgotmplZ present")
	}
	// Fold block: default-collapsed details with the fold summary.
	if !strings.Contains(page, "<details class=\"fold\">") {
		t.Fatal("fold <details> block missing")
	}
	i := strings.Index(page, "<details class=\"fold\">")
	j := strings.Index(page[i:], "</details>")
	if j < 0 {
		t.Fatal("fold details not closed")
	}
	fold := page[i : i+j]
	// Scope the main-section probe to the price card (别名行在最前，
	// 映射单元格与其它卡片的模型名会污染全文位置查询).
	card := strings.Index(page, "模型单价表")
	if card < 0 {
		t.Fatal("price card missing")
	}
	main := page[card:i] + page[i+j:]
	if strings.Contains(page[i-1:i], " open") {
		t.Error("fold details must be collapsed by default (no open attribute)")
	}
	// Main section order = whitelist declaration order.
	// Own rows match `NAME (+New badge) + — placeholder`; alias mapping
	// cells are excluded by the — placeholder requirement.
	pos := func(name string) int {
		if p := strings.Index(main, ">"+name+"</td><td class=\"name\">—</td>"); p >= 0 {
			return p
		}
		return strings.Index(main, ">"+name+" <span class=\"badge badge-new\">New</span></td><td class=\"name\">—</td>")
	}
	whitelist := []string{"example-model-8-delta", "example-model-7-delta", "example-model-7-beta", "example-model-5-delta", "example-model-6-beta", "example-model-6-gamma", "example-model-5-alpha"}
	last := -1
	for _, name := range whitelist {
		p := pos(name)
		if p < 0 {
			t.Errorf("whitelisted model %s missing from main section", name)
			continue
		}
		if p < last {
			t.Errorf("main order wrong: %s at %d before previous at %d (whitelist order violated)", name, p, last)
		}
		last = p
	}
	// Whitelisted models must NOT appear in the fold.
	for _, name := range whitelist {
		if strings.Contains(fold, ">"+name+"</td><td class=\"name\">—</td>") {
			t.Errorf("whitelisted model %s leaked into the fold section", name)
		}
	}
	// Non-whitelisted former main members now fold.
	for _, name := range []string{"example-model-5-delta-ultrafast", "example-model-5-delta-fast", "example-model-5-beta-fast", "example-model-5-beta"} {
		if !strings.Contains(fold, ">"+name+"</td><td class=\"name\">—</td>") {
			t.Errorf("non-whitelisted model %s missing from fold section", name)
		}
	}
	// example-model-6-gamma: no New badge on it.
	if n := strings.Count(main, "example-model-6-gamma</td> <span class=\"badge badge-new\""); n != 0 {
		t.Errorf("example-model-6-gamma row carries %d New badges, want 0", n)
	}
	// New badge: exactly the example-model-8- bare rows (badge inside the name
	// cell, right after the model name), never in the fold and never on
	// alias rows.
	if strings.Contains(fold, "badge-new") {
		t.Error("New badge rendered inside the folded section")
	}
	wantNew := strings.Count(main, ">example-model-8-delta <span class=\"badge badge-new\">New</span>")
	if wantNew != 1 {
		t.Errorf("example-model-8 bare rows with New badge = %d, want 1", wantNew)
	}
	if total := strings.Count(main, "<span class=\"badge badge-new\">New</span>"); total != 1 {
		t.Errorf("total New badges in main section = %d, want 1 (alias rows must not carry it)", total)
	}
	// Tier badge text is capitalized while the CSS class stays lowercase.
	if !strings.Contains(main, `<span class="badge badge-fast">Fast</span>`) {
		t.Error("fast badge must render text \"Fast\" with lowercase class")
	}
	if !strings.Contains(main, `<span class="badge badge-ultrafast">Ultrafast</span>`) {
		t.Error("ultrafast badge must render text \"Ultrafast\" with lowercase class")
	}
	if strings.Contains(main, `<span class="badge badge-fast">fast</span>`) ||
		strings.Contains(main, `<span class="badge badge-ultrafast">ultrafast</span>`) {
		t.Error("tier badge text rendered in lowercase")
	}
	// Fold content: everything else (5.x series, alias mirrors kept,
	// retired alias example-alias-beta-ultrafast) — spot-check members.
	for _, name := range []string{"example-model-4-gamma", "example-model-6-beta-fast</td>", "example-alias-beta-ultrafast</td>"} {
		if !strings.Contains(fold, name) {
			t.Errorf("fold section missing %q", name)
		}
	}
	// Fold ordering: input price desc — example-model-5-delta-ultrafast (240.00)
	// must lead before example-alias-beta-ultrafast (32.00).
	fa := strings.Index(fold, ">example-model-5-delta-ultrafast</td><td class=\"name\">—</td>")
	fs := strings.Index(fold, ">example-alias-beta-ultrafast</td><td class=\"name\">—</td>")
	if fa < 0 || fs < 0 || fa > fs {
		t.Errorf("fold order wrong: delta-uf at %d, beta-uf at %d (want input-desc)", fa, fs)
	}
}

// TestPriceRowsSeedAliasPricesUpdated: alias-keyed tiered rows render the
// tiered prices (fast ×2.5, ultrafast ×8 of their target's base) in all
// three buckets.
func TestPriceRowsSeedAliasPricesUpdated(t *testing.T) {
	page := fetchPage(t, newPageServer(t, true))
	row := func(name string) string {
		i := strings.Index(page, ">"+name+" ")
		if i < 0 {
			t.Fatalf("alias row %s missing", name)
		}
		j := strings.Index(page[i:], "</tr>")
		if j < 0 {
			t.Fatalf("row %s not terminated", name)
		}
		return page[i : i+j]
	}
	for name, want := range map[string]string{
		"example-alias-delta-fast":      "<td class=\"r\">60.00</td><td class=\"r\">3.00</td><td class=\"r\">300.00</td>",
		"example-alias-beta-fast":       "<td class=\"r\">10.00</td><td class=\"r\">0.50</td><td class=\"r\">50.00</td>",
		"example-alias-delta-ultrafast": "<td class=\"r\">192.00</td><td class=\"r\">9.60</td><td class=\"r\">960.00</td>",
	} {
		if !strings.Contains(row(name), want) {
			t.Errorf("%s row prices wrong:\n%s\nwant %s", name, row(name), want)
		}
	}
	// Alias mapping: delta/delta-fast → example-model-8-delta; delta-ultrafast
	// stays on example-model-7-delta (gen 8 has no ultrafast); beta-fast →
	// example-model-7-beta.
	for name, target := range map[string]string{
		"example-alias-beta-fast":       "example-model-7-beta",
		"example-alias-delta-fast":      "example-model-8-delta",
		"example-alias-delta-ultrafast": "example-model-7-delta",
	} {
		r := row(name)
		if !strings.Contains(r, ">"+target+"</td>") {
			t.Errorf("%s must map to %s: %s", name, target, r)
		}
	}
	// example-alias-beta-ultrafast is no longer an alias: it renders as a bare fold
	// row ("—" placeholder) at its own price-table entry.
	fi := strings.Index(page, ">example-alias-beta-ultrafast</td><td class=\"name\">—</td>")
	if fi < 0 {
		t.Fatal("retired alias example-alias-beta-ultrafast must keep a bare fold row")
	}
	fj := strings.Index(page[fi:], "</tr>")
	if !strings.Contains(page[fi:fi+fj], "<td class=\"r\">32.00</td><td class=\"r\">1.60</td><td class=\"r\">160.00</td>") {
		t.Errorf("example-alias-beta-ultrafast bare row prices wrong: %s", page[fi:fi+fj])
	}
}
