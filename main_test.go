package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCheckStrict(t *testing.T) {
	t.Setenv("ACCESS_TOKEN", "x")
	if err := checkStrict(); err == nil {
		t.Fatal("expected identity env to be rejected")
	}
	for _, k := range []string{"AUTH_FILE", "TOKEN_FILE", "LISTEN", "PROXY_LISTEN", "CPA_UPSTREAM", "DB", "PRICES"} {
		t.Setenv(k, "x")
	}
	if err := checkStrict(); err == nil {
		t.Fatal("expected all identity envs to be rejected")
	}
}

func TestCheckStrictClean(t *testing.T) {
	if err := checkStrict(); err != nil {
		t.Fatalf("clean env rejected: %v", err)
	}
}

func TestTrimSpace(t *testing.T) {
	cases := map[string]string{
		"tok\n":    "tok",
		"tok\r\n":  "tok",
		"tok \t\n": "tok",
		"tok":      "tok",
		"\n":       "",
		"a\nb\n":   "a\nb",
	}
	for in, want := range cases {
		if got := trimSpace(in); got != want {
			t.Errorf("trimSpace(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseURL(t *testing.T) {
	for _, ok := range []string{"http://127.0.0.1:8319", "https://example.com/base"} {
		if _, err := parseURL(ok); err != nil {
			t.Errorf("parseURL(%q) failed: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "127.0.0.1:8319", "ftp://x", "http://"} {
		if _, err := parseURL(bad); err == nil {
			t.Errorf("parseURL(%q) unexpectedly succeeded", bad)
		}
	}
}

func TestParentDir(t *testing.T) {
	cases := map[string]string{
		"/var/lib/x/y.db": "/var/lib/x",
		"x.db":            ".",
		"/x.db":           "/",
	}
	for in, want := range cases {
		if got := parentDir(in); got != want {
			t.Errorf("parentDir(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDrainServersWaitsForAll(t *testing.T) {
	// drainServers must return only after BOTH Shutdown calls returned;
	// otherwise main could exit and close the DB while one plane is still
	// draining. A second Shutdown on an already-shutdown server returns
	// ErrServerClosed, which lets us verify completion without timing.
	h := func(w http.ResponseWriter, r *http.Request) {}
	s1 := httptest.NewServer(http.HandlerFunc(h))
	s2 := httptest.NewServer(http.HandlerFunc(h))
	defer s1.Close()
	defer s2.Close()
	drainServers(time.Second, s1.Config, s2.Config)

	// After drainServers returns, both listeners must already be closed:
	// new requests must fail to connect on BOTH planes.
	for name, url := range map[string]string{"s1": s1.URL, "s2": s2.URL} {
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
			t.Errorf("%s still serving after drainServers returned", name)
		}
	}
}

// TestCheckStrictPerVariable: each identity-bearing variable is
// rejected on its own, including the v0.2.0 alias pair.
func TestCheckStrictPerVariable(t *testing.T) {
	all := []string{
		"AUTH_FILE", "AUTH_JSON", "AUTH_TOKEN", "TOKEN_FILE", "ACCESS_TOKEN",
		"ACCOUNT_ID", "LISTEN", "PROXY_LISTEN", "CPA_UPSTREAM", "DB", "PRICES", "ALIASES",
		"GPTQUOTA_AUTH_FILE", "GPTQUOTA_TOKEN_FILE", "GPTQUOTA_LISTEN",
		"GPTQUOTA_PROXY_LISTEN", "GPTQUOTA_CPA_UPSTREAM", "GPTQUOTA_DB",
		"GPTQUOTA_PRICES", "GPTQUOTA_ALIASES",
	}
	for _, k := range all {
		t.Run(k, func(t *testing.T) {
			t.Setenv(k, "x")
			if err := checkStrict(); err == nil || !strings.Contains(err.Error(), k) {
				t.Fatalf("checkStrict = %v, want rejection naming %s", err, k)
			}
		})
	}
}

// buildMain builds the binary with a hard timeout (a wedged toolchain
// must fail the test, not hang it).
func buildMain(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "gptquota")
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "go", "build", "-o", bin, ".").CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		t.Fatalf("go build timed out")
	}
	if err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	return bin
}

// syncBuffer collects a child's combined output while the child is
// still running (os/exec copies the pipes on its own goroutines, so
// writes race with the test's polling reads unless guarded).
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// waitForOutput polls the child's live output for want until deadline.
// Returns false on timeout (caller supplies the failure message).
func waitForOutput(out *syncBuffer, want string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(out.String(), want) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return strings.Contains(out.String(), want)
}

// childEnv returns the current environment minus every identity-bearing
// variable (and its GPTQUOTA_ prefixed forms) so a child process starts
// from the same clean state -strict demands.
func childEnv() []string {
	blocked := map[string]bool{}
	for _, k := range identityEnv {
		blocked[k] = true
		blocked["GPTQUOTA_"+k] = true
	}
	out := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		if i := strings.IndexByte(kv, '='); i > 0 && blocked[kv[:i]] {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// TestMainStartupFailsFast (M4): each startup failure path must exit
// non-zero with a PRECISE reason in stderr, BEFORE binding either port
// or creating the database. Ports are polled for the WHOLE lifetime of
// the failing child (dialing only after the process has exited would
// prove nothing — exit releases the sockets); ports come from the
// kernel's free list so an occupied static port cannot mask a failure
// to bind.
func TestMainStartupFailsFast(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	bin := buildMain(t)

	// valid baseline fixtures (fresh per case — files never shared)
	const goodPrices = `{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2}}}`
	const badPrices = `{"fallback_model":"m-fb"}` // missing "models"
	const badAliases = `{"aliases":[],"x":1}`     // unknown top-level key
	// valid prices + valid aliases whose alias has NO same-named
	// explicit price entry — exercises the CheckPrices combination
	// path (main.go), not the per-file loaders.
	const goodAliasesMissingPrice = `{"aliases":[{"alias":"no-price-fast","model":"m-fb","tier":"fast"}]}`

	// case = mutations applied to the valid flag set. A nil file content
	// means the flag is omitted entirely.
	type c struct {
		name       string
		noStrict   bool
		prices     *string // nil = omit -prices; else file content
		aliases    *string // nil = omit -aliases
		wantReason []string
	}
	cases := []c{
		{name: "missing strict flag", noStrict: true, prices: strPtr(goodPrices),
			wantReason: []string{"-strict is required"}},
		{name: "identity env set", prices: strPtr(goodPrices),
			wantReason: []string{"identity-bearing environment variable ACCESS_TOKEN is set"}},
		{name: "prices omitted", prices: nil,
			wantReason: []string{"-prices is required"}},
		{name: "invalid prices", prices: strPtr(badPrices),
			wantReason: []string{"prices.json", "missing key models"}},
		{name: "invalid aliases with valid prices", prices: strPtr(goodPrices), aliases: strPtr(badAliases),
			wantReason: []string{"aliases.json", `unknown key "x"`}},
		{name: "valid files, alias without explicit price", prices: strPtr(goodPrices), aliases: strPtr(goodAliasesMissingPrice),
			wantReason: []string{`alias "no-price-fast" has no explicit entry in the price table`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir2 := t.TempDir()
			mustWrite := func(name, content string) string {
				p := filepath.Join(dir2, name)
				if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				return p
			}
			dbPath := filepath.Join(dir2, "m.db")
			qPort, pPort := freePort(t), freePort(t)
			args := []string{
				"-listen", fmt.Sprintf("127.0.0.1:%d", qPort),
				"-proxy-listen", fmt.Sprintf("127.0.0.1:%d", pPort),
				"-cpa-upstream", "http://127.0.0.1:1",
				"-auth-file", mustWrite("auth.json", `{"access_token":"at","account_id":"a"}`),
				"-token-file", mustWrite("tok", "sekrit"),
				"-db", dbPath,
			}
			if !tc.noStrict {
				args = append(args, "-strict")
			}
			if tc.prices != nil {
				args = append(args, "-prices", mustWrite("prices.json", *tc.prices))
			}
			if tc.aliases != nil {
				args = append(args, "-aliases", mustWrite("aliases.json", *tc.aliases))
			}

			cmd := exec.Command(bin, args...)
			cmd.Env = childEnv()
			if tc.name == "identity env set" {
				cmd.Env = append(cmd.Env, "ACCESS_TOKEN=x")
			}
			out := &syncBuffer{}
			cmd.Stdout, cmd.Stderr = out, out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			// Poll BOTH ports for the child's whole lifetime as a
			// SUPPLEMENTARY probe: a dial succeeding at any instant
			// means the failing startup bound a listener before dying.
			// (The primary, race-free assertion is below: the child's
			// own output must never contain a bind marker — main only
			// logs "bound on" AFTER a listener was created.)
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			deadline := time.After(15 * time.Second)
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
		wait:
			for {
				select {
				case runErr := <-done:
					if runErr == nil {
						t.Fatalf("startup unexpectedly succeeded; output:\n%s", out.String())
					}
					break wait
				case <-deadline:
					cmd.Process.Kill() //nolint:errcheck
					<-done
					t.Fatalf("startup did not fail fast (timed out); output:\n%s", out.String())
				case <-tick.C:
					for name, port := range map[string]int{"query": qPort, "proxy": pPort} {
						if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond); err == nil {
							conn.Close()
							cmd.Process.Kill() //nolint:errcheck
							<-done
							t.Fatalf("%s port bound during failed startup; output:\n%s", name, out.String())
						}
					}
				}
			}
			for _, want := range tc.wantReason {
				if !strings.Contains(out.String(), want) {
					t.Errorf("output missing precise reason %q; got:\n%s", want, out.String())
				}
			}
			// Primary never-listened assertion: the child may have
			// exited between two 20 ms probe ticks before its listener
			// was ever observed, but the bind markers are emitted by
			// the child itself — their absence proves neither plane
			// ever bound.
			if strings.Contains(out.String(), "bound on") {
				t.Errorf("bind marker logged despite failed startup; output:\n%s", out.String())
			}
			// fail-fast contract: no side effects before the failure
			if _, err := os.Stat(dbPath); !os.IsNotExist(err) {
				t.Errorf("database created despite startup failure")
			}
		})
	}
}

// TestMainStartupBindsBoth (M4 control): start the built binary with a
// fully VALID flag set and assert, from the child's OWN output, that
// BOTH bind markers appear ("bound on" is logged only after the
// listener exists), then confirm both ports actually accept. This is
// the positive control proving the fail-fast test's no-marker
// assertion can distinguish listened from never-listened, and it
// checks BOTH planes (not just the query port).
func TestMainStartupBindsBoth(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	bin := buildMain(t)
	dir := t.TempDir()
	mustWrite := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	qPort, pPort := freePort(t), freePort(t)
	dbPath := filepath.Join(dir, "m.db")
	cmd := exec.Command(bin,
		"-strict",
		"-listen", fmt.Sprintf("127.0.0.1:%d", qPort),
		"-proxy-listen", fmt.Sprintf("127.0.0.1:%d", pPort),
		"-cpa-upstream", "http://127.0.0.1:1",
		"-auth-file", mustWrite("auth.json", `{"access_token":"at","account_id":"a"}`),
		"-token-file", mustWrite("tok", "sekrit"),
		"-db", dbPath,
		"-prices", mustWrite("prices.json", `{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2}}}`),
	)
	cmd.Env = childEnv()
	out := &syncBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Kill() //nolint:errcheck
		cmd.Wait()         //nolint:errcheck
	}()
	// Observable readiness: the child logs each marker right after the
	// corresponding bind, carrying the listener's ACTUAL address — for
	// a fixed port that is the dialed 127.0.0.1:port itself. Wait for
	// BOTH full markers before dialing anything.
	if !waitForOutput(out, fmt.Sprintf("query plane bound on 127.0.0.1:%d", qPort), 10*time.Second) {
		t.Fatalf("query bind marker never appeared; output:\n%s", out.String())
	}
	if !waitForOutput(out, fmt.Sprintf("data plane bound on 127.0.0.1:%d", pPort), 10*time.Second) {
		t.Fatalf("data-plane bind marker never appeared; output:\n%s", out.String())
	}
	// Supplementary dial check on BOTH planes (post-marker, so the
	// freePort race window has closed).
	for name, port := range map[string]int{"query": qPort, "proxy": pPort} {
		if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 2*time.Second); err != nil {
			t.Errorf("%s port not accepting after its bind marker: %v", name, err)
		} else {
			conn.Close()
		}
	}
	if _, err := os.Stat(dbPath); err != nil {
		t.Errorf("database not created after successful startup: %v", err)
	}
}

// TestMainBindFailure (M4): an occupied port must fail the startup
// non-zero with a precise reason. Each bind logs its marker
// immediately after ITS OWN success, so: holding the query port means
// NEITHER marker may appear; holding only the proxy port means the
// query marker HAS appeared (its bind succeeded) but never the
// data-plane one — and the process must still exit instead of serving
// half-configured.
func TestMainBindFailure(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	bin := buildMain(t)
	for _, tc := range []struct {
		name       string
		blockQuery bool
		want       []string
		banned     []string // markers that must NOT appear
	}{
		{name: "query port occupied", blockQuery: true,
			want:   []string{"query listener"},
			banned: []string{"query plane bound on", "data plane bound on"}},
		{name: "proxy port occupied", blockQuery: false,
			want:   []string{"proxy listener", "query plane bound on"},
			banned: []string{"data plane bound on"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			mustWrite := func(name, content string) string {
				p := filepath.Join(dir, name)
				if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				return p
			}
			qPort, pPort := freePort(t), freePort(t)
			blocked := pPort
			if tc.blockQuery {
				blocked = qPort
			}
			// Hold the blocked port for the child's whole lifetime so
			// the freePort race cannot reopen it.
			bl, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", blocked))
			if err != nil {
				t.Fatal(err)
			}
			defer bl.Close()

			cmd := exec.Command(bin,
				"-strict",
				"-listen", fmt.Sprintf("127.0.0.1:%d", qPort),
				"-proxy-listen", fmt.Sprintf("127.0.0.1:%d", pPort),
				"-cpa-upstream", "http://127.0.0.1:1",
				"-auth-file", mustWrite("auth.json", `{"access_token":"at","account_id":"a"}`),
				"-token-file", mustWrite("tok", "sekrit"),
				"-db", filepath.Join(dir, "m.db"),
				"-prices", mustWrite("prices.json", `{"fallback_model":"m-fb","models":{"m-fb":{"in_micro":1,"cached_micro":0,"out_micro":2}}}`),
			)
			cmd.Env = childEnv()
			out := &syncBuffer{}
			cmd.Stdout, cmd.Stderr = out, out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case runErr := <-done:
				if runErr == nil {
					t.Fatalf("startup unexpectedly succeeded; output:\n%s", out.String())
				}
			case <-time.After(15 * time.Second):
				cmd.Process.Kill() //nolint:errcheck
				<-done
				t.Fatalf("bind failure did not exit (timed out); output:\n%s", out.String())
			}
			for _, want := range tc.want {
				if !strings.Contains(out.String(), want) {
					t.Errorf("output missing precise reason %q; got:\n%s", want, out.String())
				}
			}
			for _, ban := range tc.banned {
				if strings.Contains(out.String(), ban) {
					t.Errorf("forbidden marker %q appeared; output:\n%s", ban, out.String())
				}
			}
		})
	}
}

// strPtr helps build the (content-pointer vs omitted) flag cases.
func strPtr(s string) *string { return &s }

// freePort asks the kernel for an unused loopback TCP port and stops
// listening again so the child can claim it.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}
