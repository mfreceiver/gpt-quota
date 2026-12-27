# gpt-quota

Self-hosted metering proxy and usage dashboard for a single OpenAI-Codex-style
subscription account. It records request usage and cost in local SQLite and shows
live quota windows on a web page. Runtime requires a Go binary, a configured upstream
proxy and local files; `make build` targets Linux amd64.

This is an unofficial project, unaffiliated with OpenAI. Live quota uses an internal,
undocumented upstream endpoint that may change or disappear; automated access may
violate applicable terms. You use it at your own risk.

## Quick start

Build with Go 1.26 or newer and `make`:

```sh
git clone https://github.com/mfreceiver/gpt-quota.git
cd gpt-quota
make build
./gptquota -h
```

Follow the [local example](examples/README.md#try-it-locally) to start both listeners
with fictional credentials and an intentionally unreachable upstream. The log lines
`query plane bound on` and `data plane bound on` indicate successful startup. Point
clients to the data plane at `http://127.0.0.1:8790/v1` using their existing API key;
open the authenticated dashboard at `http://127.0.0.1:8791/?token=<token>`. Live quota
and proxy requests require real account credentials and a reachable upstream.

For a dedicated system user, private files and production service examples, see the
[setup guide](examples/README.md#run-with-a-dedicated-system-user). Configure your
own prices: example prices are fictional. Metering rows are retained for 30 days by
default; `-retain` controls retention.

## Privacy and security

Read [SECURITY.md](SECURITY.md) before exposing either listener. `/usage` returns
upstream account identity; protect its bearer token and response as sensitive data.
A `?token=` URL can appear in logs and browser history; scripts should use the
Authorization header. The dashboard cookie lacks `Secure` for loopback HTTP, so use
TLS at a reverse proxy for network access. The data plane does not authenticate
callers: bind it to loopback or authenticate at the edge. Client IP addresses are
retained in SQLite; ensure your edge overwrites forwarded IP headers and protect the
database and access logs. Secrets stay in files you control; there is no telemetry or
update check.

## More

[Configuration, HTTP API and development](docs/reference.md) ·
[Examples](examples/README.md) · [Release guidance](docs/releasing.md) ·
[License](LICENSE) · [Third-party notices](THIRD_PARTY_NOTICES.md)
