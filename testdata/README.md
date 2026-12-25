# Test fixtures

Fictional, hand-written data used by the unit and integration tests. **No real model
names, prices or aliases appear here.**

| File | Used by | Purpose |
| --- | --- | --- |
| `prices.example.json` | `internal/prices`, `internal/meter`, `internal/server`, `internal/aliases`, `make smoke` | Example price table (37 models, three token buckets in µUSD per million tokens); doubles as the seed-table fixture and the data plane smoke config |
| `aliases.example.json` | `internal/meter`, `internal/server`, `internal/aliases`, `make smoke` | Example alias table (9 aliases, including `fast` / `ultrafast` tiers) |

The files are byte-identical copies of the user-facing examples in
[`examples/`](../examples/); a unit test in the repository root
(`go test -run TestExampleConfigMatchesTestdata .`) fails if the two copies drift apart.

Negative cases (missing files, malformed tables, duplicate keys, zero fallback price,
self-targeting aliases, …) are built inline in the tests; nothing here depends on a
deployment or on data outside the repository.
