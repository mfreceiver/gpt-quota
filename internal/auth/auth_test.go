package auth

import (
	"os"
	"path/filepath"
	"testing"
)

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadOK(t *testing.T) {
	a, err := Load(writeTemp(t, `{"access_token":"at","account_id":"aid"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if a.AccessToken != "at" || a.AccountID != "aid" {
		t.Fatalf("bad parse: %+v", a)
	}
}

func TestLoadMissingFields(t *testing.T) {
	cases := map[string]string{
		"no access_token": `{"account_id":"aid"}`,
		"no account_id":   `{"access_token":"at"}`,
		"empty":           `{}`,
		"garbage":         `not json`,
	}
	for name, body := range cases {
		if _, err := Load(writeTemp(t, body)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestTrailingGarbage(t *testing.T) {
	if _, err := Parse([]byte(`{"access_token":"at","account_id":"aid"}{"x":1}`)); err == nil {
		t.Fatal("expected trailing garbage to fail")
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load("/nonexistent/auth.json"); err == nil {
		t.Fatal("expected error for missing file")
	}
}
