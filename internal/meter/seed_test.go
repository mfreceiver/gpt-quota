package meter

import (
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/mfreceiver/gpt-quota/internal/aliases"
	"github.com/mfreceiver/gpt-quota/internal/prices"
	"github.com/mfreceiver/gpt-quota/internal/store"
)

// loadSeedPrices loads the fictional example price table (testdata/prices.example.json)
// as the test fixture — the built-in table was removed in v0.2.0.
func loadSeedPrices(t *testing.T) *prices.Table {
	t.Helper()
	pt, err := prices.Load("../../testdata/prices.example.json")
	if err != nil {
		t.Fatal(err)
	}
	return pt
}

// loadSeedAliases loads the fictional example alias table (testdata/aliases.example.json).
func loadSeedAliases(t *testing.T) *aliases.Table {
	t.Helper()
	at, err := aliases.Load("../../testdata/aliases.example.json")
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// newSeedProxy builds a proxy wired to the seed snapshots.
func newTestProxy(t *testing.T, up *httptest.Server) (*Proxy, *store.Store) {
	t.Helper()
	u, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(t.TempDir()+"/m.db", 90*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	p := &Proxy{Upstream: u, Prices: loadSeedPrices(t), Aliases: loadSeedAliases(t), Store: st}
	// Drain the async sink so the consumer goroutine never leaks.
	t.Cleanup(p.Close)
	return p, st
}

// seedPrices returns the seed price table (cached per test).
func seedPrices(t *testing.T) *prices.Table {
	t.Helper()
	return loadSeedPrices(t)
}
