// gptquota is a metering pass-through proxy + usage query sidecar for a
// single upstream account: it proxies /v1/* to the configured upstream
// base URL while metering token usage into a local SQLite database, and
// serves /usage plus a dashboard combining upstream quota percentages
// with exact local metering.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/mfreceiver/gpt-quota/internal/aliases"
	"github.com/mfreceiver/gpt-quota/internal/meter"
	"github.com/mfreceiver/gpt-quota/internal/prices"
	"github.com/mfreceiver/gpt-quota/internal/server"
	"github.com/mfreceiver/gpt-quota/internal/store"
)

// identityEnv lists environment variables that may carry tenant identity.
// Their presence is fatal at startup: identity must come only from flags.
var identityEnv = []string{
	"AUTH_FILE", "AUTH_JSON", "AUTH_TOKEN", "TOKEN_FILE", "ACCESS_TOKEN",
	"ACCOUNT_ID", "LISTEN", "PROXY_LISTEN", "CPA_UPSTREAM", "DB", "PRICES", "ALIASES",
	"GPTQUOTA_AUTH_FILE", "GPTQUOTA_TOKEN_FILE", "GPTQUOTA_LISTEN",
	"GPTQUOTA_PROXY_LISTEN", "GPTQUOTA_CPA_UPSTREAM", "GPTQUOTA_DB",
	"GPTQUOTA_PRICES", "GPTQUOTA_ALIASES",
}

func checkStrict() error {
	for _, k := range identityEnv {
		if _, ok := os.LookupEnv(k); ok {
			return fmt.Errorf("refusing to start: identity-bearing environment variable %s is set", k)
		}
	}
	return nil
}

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	var (
		strict      = flag.Bool("strict", false, "require that identity comes only from flags (mandatory)")
		listen      = flag.String("listen", "", "query-plane listen address, e.g. 127.0.0.1:8791 (required)")
		proxyListen = flag.String("proxy-listen", "", "data-plane (proxy) listen address, e.g. 127.0.0.1:8790 (required)")
		cpaUpstream = flag.String("cpa-upstream", "", "upstream API base URL that /v1/* is proxied to, e.g. http://127.0.0.1:8319 (required)")
		authFile    = flag.String("auth-file", "", "path to the upstream account auth JSON (required)")
		tokenFile   = flag.String("token-file", "", "path to file holding the bearer token for the query plane (required)")
		dbPath      = flag.String("db", "", "path to the SQLite metering database (required)")
		pricesFile  = flag.String("prices", "", "path to prices JSON (required since v0.2.0)")
		aliasesFile = flag.String("aliases", "", "path to aliases JSON (optional; empty = aliasing disabled)")
		retention   = flag.Duration("retain", 720*time.Hour, "metering record retention")
		name        = flag.String("name", "", "tenant display name shown on the dashboard (optional)")
	)
	flag.Parse()

	if !*strict {
		log.Fatal("-strict is required: identity must come only from command-line flags")
	}
	if err := checkStrict(); err != nil {
		log.Fatal(err)
	}
	if *listen == "" || *proxyListen == "" || *cpaUpstream == "" || *authFile == "" || *tokenFile == "" || *dbPath == "" {
		log.Fatal("-listen, -proxy-listen, -cpa-upstream, -auth-file, -token-file and -db are all required")
	}

	tokenBytes, err := os.ReadFile(*tokenFile)
	if err != nil {
		log.Fatalf("read token file: %v", err)
	}
	token := trimSpace(string(tokenBytes))
	if token == "" {
		log.Fatal("token file is empty")
	}

	upstream, err := parseURL(*cpaUpstream)
	if err != nil {
		log.Fatalf("parse -cpa-upstream: %v", err)
	}

	// Config load + validation happens BEFORE any store open or
	// listener: a bad table must fail without side effects.
	pt, err := prices.Load(*pricesFile)
	if err != nil {
		log.Fatal(err)
	}
	at, err := aliases.Load(*aliasesFile)
	if err != nil {
		log.Fatal(err)
	}
	if err := at.CheckPrices(pt); err != nil {
		log.Fatalf("aliases: %v", err)
	}
	log.Printf("config: prices=%s models=%d fallback=%s price_table_sha256=%s", *pricesFile, pt.Len(), pt.Fallback(), pt.SHA256())
	log.Printf("config: aliases=%s aliases=%d alias_table_sha256=%s", aliasPathLabel(*aliasesFile), at.Len(), at.SHA256())

	if err := os.MkdirAll(parentDir(*dbPath), 0o700); err != nil {
		log.Fatalf("create db dir: %v", err)
	}
	st, err := store.Open(*dbPath, *retention)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	qs := server.New(*authFile, server.Options{Token: token, Prices: pt, Aliases: at, Store: st, DisplayName: *name})
	go qs.PruneDaily(ctx, *retention)

	px := &meter.Proxy{Upstream: upstream, Prices: pt, Aliases: at, Store: st}

	querySrv := &http.Server{
		Addr:              *listen,
		Handler:           qs.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	proxySrv := &http.Server{
		Addr:              *proxyListen,
		Handler:           px.Handler(),
		ReadHeaderTimeout: 30 * time.Second,
	}
	// Shutdown both planes concurrently, but WAIT for both Shutdown calls
	// to return before main exits — otherwise querySrv.ListenAndServe
	// returning first would let main exit (and defer st.Close() drop the
	// DB) while the data plane is still draining in-flight requests.
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		drainServers(5*time.Second, querySrv, proxySrv)
		// Drain the async metering sink after both planes finished
		// draining in-flight requests: queued records are persisted
		// before main exits and the deferred store close.
		px.Close()
	}()

	// Bind BOTH listeners before serving anything, and log one
	// observable marker PER PLANE, each immediately after ITS OWN bind
	// succeeded — a marker means "this listener exists", never "the
	// whole process is ready". The logged address is the listener's
	// ACTUAL Addr(), so a `:0` listen address reports the
	// kernel-assigned port a smoke test can then dial. The fail-fast
	// contract (config rejected → no marker at all; proxy bind fails →
	// query marker present, data marker absent) is testable from the
	// child's own output instead of from port-polling races.
	ql, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatalf("query listener: %v", err)
	}
	defer ql.Close()
	log.Printf("gptquota query plane bound on %s", ql.Addr())
	pl, err := net.Listen("tcp", *proxyListen)
	if err != nil {
		log.Fatalf("proxy listener: %v", err)
	}
	defer pl.Close()
	log.Printf("gptquota data plane bound on %s -> %s", pl.Addr(), *cpaUpstream)

	go func() {
		if err := proxySrv.Serve(pl); err != nil && err != http.ErrServerClosed {
			log.Fatalf("proxy serve: %v", err)
		}
	}()

	if err := querySrv.Serve(ql); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
	<-shutdownDone // both planes fully drained before DB close / exit
}

// drainServers concurrently shuts down all servers and returns only after
// EVERY Shutdown call has returned, so the caller can safely close shared
// resources (the metering DB) afterwards — the data plane finishes
// draining in-flight requests before the process exits.
func drainServers(timeout time.Duration, servers ...*http.Server) {
	var wg sync.WaitGroup
	for _, s := range servers {
		wg.Add(1)
		go func(s *http.Server) {
			defer wg.Done()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			if err := s.Shutdown(shutdownCtx); err != nil {
				log.Printf("shutdown %s: %v", s.Addr, err)
			}
		}(s)
	}
	wg.Wait()
}

// aliasPathLabel renders the -aliases path for the startup log; an
// empty path means aliasing disabled.
func aliasPathLabel(p string) string {
	if p == "" {
		return "(disabled)"
	}
	return p
}

func trimSpace(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r' || s[len(s)-1] == ' ' || s[len(s)-1] == '\t') {
		s = s[:len(s)-1]
	}
	return s
}

func parseURL(s string) (*url.URL, error) {
	u, err := url.Parse(s)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("scheme must be http or https, got %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("host is empty")
	}
	return u, nil
}

func parentDir(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			if i == 0 {
				return "/"
			}
			return p[:i]
		}
	}
	return "."
}
