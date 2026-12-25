# Security Policy

## Supported versions

Only the latest release on the default branch receives security fixes. There are no
backport branches; the service is a single static binary, so upgrading is a file
replacement plus a restart.

## Scope and threat model

`gptquota` is a **single-account, single-tenant** metering proxy and dashboard,
designed to run on a host you control with both listeners on loopback or behind a
reverse proxy you operate. Keep the following in mind when you deploy it:

* **One bearer token guards the whole query plane.** It is compared in constant
  time and read from `-token-file` once at startup (restart to rotate it). There is
  no per-user authentication, no rate limiting and no account isolation — if several
  people can reach the query plane, they can all read the same data.
* **The data plane does not authenticate clients itself.** It forwards `/v1/*`
  (including the caller's `Authorization` header) to the configured upstream, which is
  expected to reject bad credentials. Bind it to loopback, or put an authenticating
  reverse proxy in front of it.
* **`-strict` is mandatory.** All identity (upstream URL, auth file, token, database
  path, price table) must come from flags; the process refuses to start if the
  corresponding environment variables are set, so a stray exported variable cannot
  redirect an instance.
* **Fail closed.** Upstream connection failures produce a `502` JSON error instead of
  an unmetered pass-through, and a malformed price or alias table aborts startup
  before any listener is opened.

## Deployment checklist

* Run one process per upstream account, as an unprivileged user, under a hardened
  service manager (see [`examples/gptquota.service`](examples/gptquota.service)).
  Give every instance its own database file and config directory.
* Bind both listeners to `127.0.0.1` (or another address only your reverse proxy can
  reach) and terminate TLS at the reverse proxy.
* Store the upstream account's auth JSON, the token file and the price table outside
  the repository, owned by root and readable only by the service user
  (`0640` root:<service-group>). Never commit them.
* Dashboard over HTTPS only. The session cookie is `HttpOnly` + `SameSite=Lax` but is
  sent **without `Secure`** because the dashboard may be served over plain HTTP on a
  loopback admin port; a TLS reverse proxy is what keeps it off the network in clear.
* Overwrite client-supplied `X-Real-IP` and `X-Forwarded-For` at the edge — the first
  one is what `gptquota` records as `source_ip`, and it trusts whoever is in front of
  it.
* Prefer `Authorization: Bearer …` over `?token=` for anything scripted or shared:
  a query-string token ends up in browser history, in proxy access logs and in the
  `Referer` header. Access logs that captured such URLs should be treated as secret.
* Add at the edge the browser headers the service does not set itself:
  `Referrer-Policy: no-referrer`, `X-Content-Type-Options: nosniff`,
  `X-Frame-Options: DENY` (or a `Content-Security-Policy` with `frame-ancestors 'none'`).
  The dashboard renders from an embedded template with inline script/style and no
  external resources, so a CSP needs to allow inline content or be tuned to the page.
* Protect the reverse-proxy access logs and the SQLite database: they contain client
  IP addresses, request metadata and upstream account identity (see the
  [README](README.md#privacy-and-security)).
* Log output goes to stdout/stderr and may include paths, model names and account
  labels given via `-name` — route it somewhere you control.

## Privacy notes for issue reports

When you open an issue, **redact first**:

* upstream `access_token` / `account_id` values and any part of the auth JSON,
* bearer tokens, cookies, `?token=` URLs,
* real tenant names, internal or tailnet hostnames and IP addresses, home-directory
  paths,
* exported rows from `/usage` (they carry the upstream account identity).

`example.com`, `example.test`, `192.0.2.1` and `example-model-a` are good stand-ins.
Do not attach a database file or a price table from a real deployment; the fictional
tables in [`examples/`](examples/) are enough to reproduce configuration problems.

## Reporting a vulnerability

Please **do not open a public issue** for a suspected vulnerability. If private
vulnerability reporting is enabled on the repository (GitHub tab
**Security → Report a vulnerability**), use it — it keeps the report private. If that
button is missing, contact the maintainer privately through the GitHub profile linked
on the repository front page instead.

Include the affected version or commit, the configuration shape (flags only, no
secrets), the steps to reproduce and the impact you observed. An initial response is
targeted within a few days; if a fix is warranted it ships in a new release and the
reporter is credited in the release notes unless they prefer otherwise.
