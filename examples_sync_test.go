package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// TestExampleConfigMatchesTestdata keeps the user-facing example tables in
// examples/ byte-identical to the test fixtures in testdata/, so the README
// never advertises a table the tests do not exercise.
func TestExampleConfigMatchesTestdata(t *testing.T) {
	for _, name := range []string{"prices.example.json", "aliases.example.json"} {
		t.Run(name, func(t *testing.T) {
			want, err := os.ReadFile(filepath.Join("testdata", name))
			if err != nil {
				t.Fatalf("fixture: %v", err)
			}
			got, err := os.ReadFile(filepath.Join("examples", name))
			if err != nil {
				t.Fatalf("example: %v", err)
			}
			if !bytes.Equal(want, got) {
				t.Fatalf("examples/%s differs from testdata/%s; copy the fixture over it", name, name)
			}
		})
	}
}
