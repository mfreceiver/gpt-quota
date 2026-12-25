# gptquota — standalone repo (module github.com/mfreceiver/gpt-quota)

BINARY := gptquota

.PHONY: build test vet fmt check clean smoke

build:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o $(BINARY) .

test:
	go test -race -count=1 ./...

vet:
	go vet ./...

fmt:
	gofmt -l .

check: fmt vet test build

clean:
	rm -f $(BINARY)

# quick local smoke: build in an ISOLATED temp dir, then run the seed
# config against an unreachable dummy upstream (v0.2.0: -prices
# required; -aliases optional) with BOTH listeners on :0 — the process
# logs the kernel-assigned address of each plane right after its bind
# ("query/data plane bound on 127.0.0.1:PORT", actual Addr(), not the
# :0 request), and the smoke waits for those log lines and asserts over
# HTTP against exactly those addresses. No port-probing (000 is not a
# free-port proof) and no kill -0 port-ownership guesses: the address
# comes from the process itself. Every curl carries --max-time.
smoke:
	@set -eu; \
	  SMOKEDIR=$$(mktemp -d /tmp/gptquota-smoke.XXXXXX); \
	  PID=""; \
	  cleanup() { \
	    if [ -n "$$PID" ]; then kill "$$PID" 2>/dev/null || true; wait "$$PID" 2>/dev/null || true; fi; \
	    rm -rf "$$SMOKEDIR"; \
	  }; \
	  trap cleanup EXIT; \
	  printf '{"access_token":"at","account_id":"acct"}' > "$$SMOKEDIR/auth.json"; \
	  printf 'devtoken' > "$$SMOKEDIR/token"; \
	  echo "--- smoke: building in isolated dir $$SMOKEDIR ---"; \
	  go build -o "$$SMOKEDIR/gptquota" .; \
	  echo "--- smoke: starting gptquota with :0 listeners ---"; \
	  "$$SMOKEDIR/gptquota" -strict -listen "127.0.0.1:0" -proxy-listen "127.0.0.1:0" \
	    -cpa-upstream http://127.0.0.1:1 -auth-file "$$SMOKEDIR/auth.json" \
	    -token-file "$$SMOKEDIR/token" -db "$$SMOKEDIR/m.db" \
	    -prices testdata/prices.example.json -aliases testdata/aliases.example.json > "$$SMOKEDIR/log" 2>&1 & \
	  PID=$$!; \
	  wait_addr() { \
	    marker="$$1"; \
	    for i in $$(seq 1 100); do \
	      if ! kill -0 $$PID 2>/dev/null; then \
	        echo "SMOKE FAIL: gptquota exited during startup; log:" >&2; cat "$$SMOKEDIR/log" >&2; return 1; \
	      fi; \
	      a=$$(grep -oE "$$marker 127\.0\.0\.1:[0-9]+" "$$SMOKEDIR/log" 2>/dev/null | head -1 | sed 's/.*on //' || true); \
	      if [ -n "$$a" ]; then echo "$$a"; return 0; fi; \
	      sleep 0.1; \
	    done; \
	    echo "SMOKE FAIL: $$1 marker never appeared in log:" >&2; cat "$$SMOKEDIR/log" >&2; return 1; \
	  }; \
	  QADDR=$$(wait_addr "query plane bound on"); \
	  PADDR=$$(wait_addr "data plane bound on"); \
	  echo "--- smoke: query plane $$QADDR, data plane $$PADDR ---"; \
	  echo "--- assert: no token -> 401 (query plane) ---"; \
	  code=$$(curl -s -o /dev/null -w '%{http_code}' --max-time 3 "http://$$QADDR/usage/requests") \
	    || { echo "SMOKE FAIL: 401-probe curl failed (transport error)"; exit 1; }; \
	  test "$$code" = "401" || { echo "SMOKE FAIL: expected 401 without token, got $$code"; exit 1; }; \
	  echo "--- assert: token -> 200 + JSON body ---"; \
	  body=$$(curl -sf --max-time 3 -H 'Authorization: Bearer devtoken' "http://$$QADDR/usage/requests") \
	    || { echo "SMOKE FAIL: authenticated /usage/requests curl failed"; exit 1; }; \
	  echo "$$body" | grep -q '"requests"' || { echo "SMOKE FAIL: /usage/requests body missing requests field: $$body"; exit 1; }; \
	  echo "--- assert: data plane of THIS instance answers (404 JSON on a non-/v1 path) ---"; \
	  pcode=$$(curl -s -o /dev/null -w '%{http_code}' --max-time 3 "http://$$PADDR/notv1") \
	    || { echo "SMOKE FAIL: data-plane probe curl failed (transport error)"; exit 1; }; \
	  test "$$pcode" = "404" || { echo "SMOKE FAIL: proxy plane answered $$pcode, want 404 (only /v1/ is proxied)"; exit 1; }; \
	  if ! kill -0 $$PID 2>/dev/null; then echo "SMOKE FAIL: instance died mid-smoke; log:"; cat "$$SMOKEDIR/log"; exit 1; fi; \
	  echo "--- assert: prices API carries the FULL seed fingerprint ---"; \
	  FP=$$( { printf 'gptquota.prices.v1\nfallback=%s\n' "$$(jq -r .fallback_model testdata/prices.example.json)"; \
	    jq -r '.models | to_entries | sort_by(.key)[] | "\(.key):\(.value.in_micro)/\(.value.cached_micro)/\(.value.out_micro)"' testdata/prices.example.json; } \
	    | sha256sum | cut -c1-16 ); \
	  echo "expected price_table_sha256=$$FP"; \
	  pbody=$$(curl -sf --max-time 3 -H 'Authorization: Bearer devtoken' "http://$$QADDR/usage/prices") \
	    || { echo "SMOKE FAIL: /usage/prices curl failed (transport error)"; exit 1; }; \
	  echo "$$pbody" | grep -q "\"price_table_sha256\":\"$$FP\"" \
	    || { echo "SMOKE FAIL: /usage/prices fingerprint mismatch (want $$FP)"; exit 1; }; \
	  echo "SMOKE OK"; exit 0
