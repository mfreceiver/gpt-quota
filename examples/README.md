# Examples

Everything in this directory is **fictional and illustrative**. Model names such as
`example-model-5-alpha` or `example-alias-beta-fast` do not exist, the prices are made-up
round numbers, and the addresses are loopback / documentation addresses
(RFC 5737, RFC 2606). Nothing here describes a real deployment.

| File | Purpose |
| --- | --- |
| [`prices.example.json`](prices.example.json) | Example price table for the `-prices` flag (37 models, all three buckets in µUSD per million tokens) |
| [`aliases.example.json`](aliases.example.json) | Example model-alias table for the optional `-aliases` flag (9 aliases) |
| [`gptquota.service`](gptquota.service) | Hardened systemd unit for one single-account instance |
| [`nginx.conf.example`](nginx.conf.example) | Reverse-proxy snippet that exposes the dashboard and API behind a path prefix |

The two JSON files are byte-identical copies of the test fixtures in
[`testdata/`](../testdata/); a unit test (`go test .`) fails if they drift apart.

## Try it locally

The binary refuses to start without `-strict` and without all identity coming from
flags, so a minimal local run looks like this (the upstream is unreachable on purpose —
the query plane still serves the local metering data):

```sh
make build
mkdir -p /tmp/gq && printf '{"access_token":"at","account_id":"acct"}' > /tmp/gq/auth.json
printf 'devtoken' > /tmp/gq/token
./gptquota -strict \
  -listen 127.0.0.1:8791 -proxy-listen 127.0.0.1:8790 \
  -cpa-upstream http://127.0.0.1:8319 \
  -auth-file /tmp/gq/auth.json -token-file /tmp/gq/token -db /tmp/gq/m.db \
  -prices examples/prices.example.json -aliases examples/aliases.example.json
# dashboard: http://127.0.0.1:8791/?token=devtoken   (local only — see README, privacy)
```

`make smoke` runs the same thing against an unreachable upstream in an isolated
temporary directory and asserts on the query and data planes (needs `curl` and `jq`).

## Run with a dedicated system user

Run these commands from the repository root on Linux. Configure a reachable upstream before forwarding real requests.

Create a private directory with the three files the process needs and start it
(**all example names, prices and addresses here are fictional**, see
[examples](README.md)):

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
hardened unit in [`gptquota.service`](gptquota.service); behind a
reverse proxy see [`nginx.conf.example`](nginx.conf.example).

## Price table

```json
{
  "fallback_model": "example-model-4-gamma",
  "models": {
    "example-model-5-alpha": { "in_micro": 400000, "cached_micro": 40000, "out_micro": 2000000 },
    "example-model-5-beta":  { "in_micro": 4000000, "cached_micro": 400000, "out_micro": 16000000 }
  }
}
```

* `in_micro` / `cached_micro` / `out_micro` are **micro-USD per million tokens**
  (µUSD/Mtok): `400000` = 0.40 USD per million tokens.
* `fallback_model` must be listed in `models` and must not be all-zero; requests for
  models missing from the table are priced at the fallback and logged.
* Entries with all three buckets at `0` are valid and are hidden on the dashboard
  (used in the example for image and review models).
* The schema is strict: unknown or duplicate keys, missing fields, negative or
  non-integer values, or an invalid fallback abort startup before anything is opened.
* Models whose name ends in `-fast` / `-ultrafast` are **not** special to the price
  loader: they are ordinary entries whose price a deployer pre-computes (the example
  uses 2.5× and 8× of the base model) so that tiered aliases can point at them.

## Alias table

```json
{
  "aliases": [
    { "alias": "example-alias-beta",      "model": "example-model-7-beta", "tier": "" },
    { "alias": "example-alias-beta-fast", "model": "example-model-7-beta", "tier": "fast" }
  ]
}
```

* Every enabled alias must also have an explicit entry of the same name in the price
  table (startup fails otherwise).
* `tier` is one of `""`, `"fast"`, `"ultrafast"`. A non-empty tier injects
  `"service_tier": "<tier>"` at the root of the proxied request body and rewrites
  `model` to the target model.
* Aliases are unique, cannot point at themselves or at another alias, and several
  aliases may share one target model.
* Omitting `-aliases`, passing an empty path, or `{"aliases":[]}` disables aliasing.
