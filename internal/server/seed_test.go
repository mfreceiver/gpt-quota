package server

import (
	"testing"

	"github.com/mfreceiver/gpt-quota/internal/aliases"
	"github.com/mfreceiver/gpt-quota/internal/prices"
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
