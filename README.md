# gpt-quota

Self-hosted **metering proxy + usage dashboard for a single OpenAI-Codex-style
subscription account**. `gptquota` (one small static Go binary, SQLite inside, no
external services) sits between your OpenAI-compatible clients and the upstream API,
records every request's token usage and cost, and combines the numbers with the
account's live quota windows on a single web page and a small JSON API.

* one process = one upstream account (single-tenant by design)
* two listeners: a transparent **data plane** for `/v1/*` and an authenticated
  **query plane** (`/usage*` JSON API + dashboard)
* zero dependencies at runtime: static binary, one SQLite file, plain-JSON config
* licence: [Apache-2.0](LICENSE) — see [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)

> [!IMPORTANT]
> **Unofficial project.** `gpt-quota` is not affiliated with, endorsed by or
> supported by OpenAI. "OpenAI", "ChatGPT" and "Codex" are trademarks of their
> owner and are used only to describe what the tool talks to.
>
> The quota part reads `https://chatgpt.com/backend-api/wham/usage`, an
> **internal, undocumented endpoint** that the official desktop client uses. It
> can change or disappear at any time, and automating access to it with your
> account credentials may be considered a violation of the applicable terms of
> service. You use this software entirely at your own risk; the authors are not
> responsible for any consequence for your account.

## How it works

```
            ┌──────────────────────────── one process, one account ────────────────────────────┐
 clients ──►│ data plane  (-proxy-listen, e.g. 127.0.0.1:8790)                                │
 (API keys)│   /v1/*  ── transparent reverse proxy ──►  upstream API base URL (-cpa-upstream)   │
            │     · alias rewrite + optional service tier, /v1/models augmentation             │
            │     · usage parsed from the terminal frame/body of every response                │
            │                │ rows written to SQLite (-db)                                     │
 browser ──►│ query plane (-listen, e.g. 127.0.0.1:8791)  Bearer token (-token-file)            │
 scripts    │   GET /              dashboard (embedded page, no external assets)                │
            │   GET /usage         live quota JSON from the upstream account ① + local metering  │
            │   GET /usage/requests · /usage/daily · /usage/prices   local statistics            │
            └────────────────────────────────────────────────────────────────────────────────────┘
 ① https://chatgpt.com/backend-api/wham/usage, called with the account auth JSON (-auth-file).
```

* **Data plane.** Forwards `/v1/*` to the configured upstream with all request
  headers (including the caller's `Authorization`) and streams responses through
  unbuffered, so Server-Sent Events work unchanged. Only `POST /v1/chat/completions`,
  `/v1/completions` and `/v1/responses` are metered; other `/v1/*` calls (and
  `GET /v1/models`, which only gets the alias names appended) pass through without a
  row. The request body is left alone except for the optional alias rewrite; the
  response body passes through byte-for-byte while a bounded copy is inspected for the
  final `usage` block (Responses API `response.completed`, Chat Completions final
  `data:` frame, or the `usage` object of a non-streaming body; gzip/deflate/zstd
  bodies are decoded for inspection only). A stream that ends without a usage block
  is still recorded, with zero tokens and `usage_complete=false`. If the upstream
  cannot be reached the client gets a `502` JSON error — requests are never forwarded
  unmetered. Anything outside `/v1/` gets a `404`.
* **Query plane.** `GET /usage` calls the upstream quota endpoint live (the auth
  file is re-read before every call, so a rotated token needs no restart), returns
  the upstream JSON unchanged and adds a top-level `meter` object with locally
  metered tokens, exact cost, and the estimated pool/remaining tokens derived from
  the reported `used_percent`. The other endpoints are served from SQLite.
* **Cost.** `cost_micro` is micro-USD (`1_000_000` = 1 USD) computed from the price
  table you provide. There is no built-in table and no network fetch of prices:
  you own the numbers.

## Quick start

Requirements: Go 1.26 or newer, `make`. Runtime needs nothing else.

```sh
git clone https://github.com/mfreceiver/gpt-quota.git
cd gpt-quota
make build                      # -> ./gptquota (CGO_ENABLED=0, linux/amd64, -trimpath)
./gptquota -h
```

Create a private directory with the three files the process needs and start it
(**all example names, prices and addresses here are fictional**, see
[examples/](examples/README.md)):

```sh
sudo useradd --system --home-dir /var/lib/gptquota --shell /usr/sbin/nologin gptquota
sudo install -d -m 0750 -o root -g gptquota /etc/gptquota
sudo install -d -m 0700 -o gptquota -g gptquota /var/lib/gptquota

# 1) the upstream account's auth JSON — copy from wherever your client keeps it (secret!)
sudo install -m 0640 -o root -g gptquota /path/to/auth.json /etc/gptquota/auth.json

# 2) a bearer token for the query plane
printf '%s\n' "$(head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')" | sudo install -m 0640 -o root -g gptquota /dev/stdin /etc/gptquota/token

# 3) your price table (and, optionally, alias table) — start from the fictional examples
sudo install -m 0640 -o root -g gptquota examples/prices.example.json /etc/gptquota/prices.json

sudo setpriv --reuid gptquota --regid gptquota --init-groups ./gptquota -strict \
  -listen 127.0.0.1:8791 -proxy-listen 127.0.0.1:8790 \
  -cpa-upstream http://127.0.0.1:8319 \
  -auth-file /etc/gptquota/auth.json -token-file /etc/gptquota/token \
  -db /var/lib/gptquota/m.db -prices /etc/gptquota/prices.json \
  -name example
```

Log lines `query plane bound on 127.0.0.1:8791` and `data plane bound on
127.0.0.1:8790 -> http://127.0.0.1:8319` mark a successful start. Point clients at
`http://127.0.0.1:8790/v1` (same API key as before) and open
`http://127.0.0.1:8791/?token=<token>` in a browser. For a long-running setup use the
hardened unit in [`examples/gptquota.service`](examples/gptquota.service); behind a
reverse proxy see [`examples/nginx.conf.example`](examples/nginx.conf.example).

### Flags

| Flag | Meaning |
| --- | --- |
| `-strict` | Mandatory. Refuses to start when identity-bearing environment variables (`AUTH_FILE`, `TOKEN_FILE`, `ACCESS_TOKEN`, `LISTEN`, `CPA_UPSTREAM`, `DB`, `PRICES`, … and their `GPTQUOTA_` variants) are set, so an exported variable can never redirect an instance. |
| `-listen` | Query-plane bind address, e.g. `127.0.0.1:8791` (required). |
| `-proxy-listen` | Data-plane bind address, e.g. `127.0.0.1:8790` (required). |
| `-cpa-upstream` | Base URL of the upstream API that `/v1/*` is proxied to (required). |
| `-auth-file` | Path to the upstream account's auth JSON: `{"access_token":"…","account_id":"…"}` (required; re-read before each `/usage` call). |
| `-token-file` | File holding the bearer token for the query plane (required; read once at startup — restart to rotate). |
| `-db` | SQLite database path; the parent directory is created with `0700` (required). |
| `-prices` | Price table JSON, strict schema (required). |
| `-aliases` | Alias table JSON (optional; omitted = aliasing disabled). |
| `-retain` | Retention of metering rows, default `720h` (30 days); `0` or less keeps rows forever. Pruned at startup and then daily. |
| `-name` | Display name shown on the dashboard (optional). |

Configuration is validated **before** anything is opened: an invalid price or alias
table, a fallback with an all-zero price, or an alias without a price entry aborts
startup with a message naming the flag, path and field.

## HTTP API

All query-plane endpoints are `GET`-only and answer `Cache-Control: no-store`.
Authentication is `Authorization: Bearer <token>`; the dashboard also accepts
`?token=` and a session cookie (see [Dashboard](#dashboard)). Errors are JSON:
`{"error":"unauthorized"}` with `401`, `{"error":"invalid from/to"}` with `400`,
`{"error":"upstream status <code>"}` / `upstream request failed` with `502`, and
`upstream request timed out` with `504`. Error messages never echo paths or ids.

| Endpoint | Query parameters | Returns |
| --- | --- | --- |
| `/usage` | – | Upstream quota JSON verbatim **plus** a top-level `meter` object (below). |
| `/usage/requests` | `from`, `to` (`YYYY-MM-DD`, `YYYY-MM-DD HH:MM` or RFC3339), `model`, `page` | One page of individual requests: `{from?, to?, model?, page, page_size: 20, pages, total, requests: [...], models: [...]}` (`models` = distinct model names in the range, for filter lists). |
| `/usage/daily` | `from`, `to` | Natural days × model for at most 90 days: `{from?, to?, days: [{date, models: [...]}]}`; each model row has the counters of `meter.models` plus `avg_ttft_s` and `avg_tokens_per_sec` (arithmetic means over the requests where the value exists, `null` otherwise). |
| `/usage/prices` | – | The loaded table: `{price_table_sha256, fallback_model, models: {<name>: {in_micro, cached_micro, out_micro}}}`. |

A request row looks like this (null means "not measurable"):

```json
{"id":42,"ts":"2026-01-01T08:00:00.123456789Z","model":"example-model-5-alpha",
 "prompt_tokens":1203,"cached_tokens":0,"completion_tokens":455,"cost_micro":1312,
 "usage_complete":true,"source_ip":"192.0.2.10","status":1,
 "ttft_s":0.4,"tokens_per_sec":119}
```

`status` is the upstream response status (`1` is the sentinel for a `200` SSE
stream). `ttft_s` is the time between the upstream response headers and the first
body byte (seconds, one decimal); `gen_ms` (last byte − first byte) and
`tokens_per_sec` (completion tokens ÷ `gen_ms`, whole tokens/s) exist only for
complete `200` event-stream responses with a measurable duration.

The `meter` object in `/usage`:

```json
"meter": {
  "windows": [{
    "kind": "primary",
    "used_percent": 12.5, "reset_at": 1767300000, "reset_after_seconds": 86400,
    "window_seconds": 604800, "started_at": 1766695200,
    "metered_tokens": 987654, "metered_cost_micro": 432100,
    "est_pool_tokens": 7901232, "est_remaining_tokens": 6913578, "est_pool_cost_micro": 3456800.0,
    "models": [{"model": "example-model-5-alpha", "requests": 120, "prompt": 100000,
                "cached": 20000, "completion": 50000, "cost_micro": 60000,
                "current_price_missing": false}]
  }],
  "price_table_sha256": "0123456789abcdef",
  "generated_at": "2026-01-01T08:00:00Z",
  "note": "metered_* are exact local metering; est_* are pool-size estimates calibrated from used_percent; …",
  "fallback_models": ["some-unlisted-model"]
}
```

* `metered_*` sums the local rows recorded since the window started
  (`reset_at − window_seconds`) — exact values from your price table.
* `est_pool_tokens = metered_tokens ÷ used_percent × 100`,
  `est_remaining_tokens = est_pool_tokens − metered_tokens`; both are `null` until
  the window has metered tokens and a non-zero `used_percent`.
* `fallback_models` (omitted when empty) lists models that were priced with the
  fallback entry because they are missing from the current table — their cost is an
  estimate.
* Time boundaries for `/usage/requests` and `/usage/daily` are fixed to
  **UTC+8** regardless of the server time zone; `from` defaults to the start of the
  current day and `to` is exclusive.

## Dashboard

`GET /` renders a single page (Chinese UI, embedded template, no external assets)
with the quota windows, a custom period form, the latest 20 requests, a daily × model
table and the price table. Opening `/?token=<token>` exchanges the token for an
`HttpOnly` `SameSite=Lax` cookie (`gq_auth`, 30 days, no `Path` so it stays scoped to
whatever prefix the reverse proxy uses) and redirects to the same URL without the
query string; subsequent visits need no token. The 登出 (log out) button forgets the
cookie. The page works unchanged behind a path prefix because every link is a
query-string-only relative URL.

## Configuration

Both tables are strict JSON — unknown or duplicate keys, missing fields, negative or
non-integer prices abort startup. See [examples/README.md](examples/README.md) for
annotated, fictional versions of both files.

**Price table** (`-prices`), micro-USD per million tokens:

```json
{
  "fallback_model": "example-model-4-gamma",
  "models": {
    "example-model-5-alpha": {"in_micro": 400000, "cached_micro": 40000, "out_micro": 2000000},
    "example-model-4-gamma": {"in_micro": 2000000, "cached_micro": 200000, "out_micro": 10000000}
  }
}
```

The fallback must be listed and must not be all-zero; requests for models missing
from the table are priced with it and logged. Entries with all three buckets at `0`
are valid and hidden on the dashboard (handy for flat-priced models).

**Alias table** (`-aliases`, optional):

```json
{"aliases": [
  {"alias": "example-alias-beta",      "model": "example-model-7-beta", "tier": ""},
  {"alias": "example-alias-beta-fast", "model": "example-model-7-beta", "tier": "fast"}
]}
```

Clients may then call `model: "example-alias-beta"`; the proxy rewrites `model` to the
target and, for a non-empty `tier`, adds `"service_tier": "<tier>"` to the request
body. Aliases are unique, cannot chain, and every alias needs its own same-named price
entry (so you decide what a tiered request costs). Edge cases are deliberate: an
alias request with a compressed (`Content-Encoding`) body or with an explicit
`service_tier` is rejected with `400` rather than silently forwarded without the
alias; a body that is not a JSON object or exceeds 64 MiB is forwarded untouched.
Only `GET /v1/models` is touched besides the metered routes: the alias names are
added to its model list (up to an 8 MiB response, otherwise passed through).

## Privacy and security

Read [SECURITY.md](SECURITY.md) before exposing either listener. The essentials:

* **`/usage` returns upstream account identity.** The endpoint proxies the upstream
  quota JSON verbatim, which includes the account's identifier — treat the bearer
  token like a password and the JSON like PII.
* **`?token=` lands in logs and history.** Use `Authorization: Bearer …` for scripts;
  a token in a URL is recorded by every access log on the path and by the browser.
* **Cookie `Secure` / TLS.** The session cookie is sent without `Secure` so the
  dashboard works on a plain-HTTP loopback port; when serving it over a network,
  terminate TLS at a reverse proxy and never expose the query plane over HTTP.
* **`source_ip` is retained for 30 days** by default (`-retain`): the client address is
  taken from `X-Real-IP`, then the first `X-Forwarded-For` entry, then the TCP peer —
  make sure your edge overwrites those headers. The database file and the proxy's
  access logs deserve the same protection as the data plane's API keys.
* **The data plane does not authenticate callers**; it relies on the upstream to
  reject bad credentials. Bind it to loopback or authenticate at the edge.
* **Secrets stay in files you control.** Nothing is sent anywhere except the two
  upstream endpoints you configure; no telemetry, no update checks.

## Development

```sh
make test     # go test -race -count=1 ./...
make vet      # go vet ./...
make fmt      # gofmt -l .   (must print nothing)
make check    # fmt + vet + test + build
make smoke    # end-to-end smoke in an isolated temp dir (needs curl and jq)
```

Static build for any platform, without cgo and without embedding local paths:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o gptquota .
go version -m ./gptquota     # shows the module versions actually linked
```

Layout:

```
main.go                 flags, -strict checks, wiring, graceful shutdown
internal/auth/          auth JSON parsing (access_token, account_id)
internal/wham/          client for the upstream quota endpoint
internal/prices/        strict price-table loader
internal/aliases/       strict alias-table loader
internal/meter/         data plane: proxy, usage parsing, metering, cost
internal/server/        query plane: /usage* API, meter aggregation, dashboard page
internal/store/         SQLite schema, inserts, queries, retention
examples/               fictional example tables, systemd unit, nginx snippet
testdata/               the same tables as test fixtures (kept identical by a test)
```

Tests use only fictional fixtures from `testdata/` and local `httptest` servers;
the suite needs no Internet access.

## License

[Apache-2.0](LICENSE). Third-party components and their notices are listed in
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md). Security reports: [SECURITY.md](SECURITY.md).
