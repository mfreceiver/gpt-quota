# Release guidance

When preparing a first release, describe the actual artifact's OS and architecture,
required configuration and default data retention. Summarize user-visible changes and
any upgrade or data-handling steps in the version notes; keep those facts in one place
for that version. Verify that the tag, source and artifacts correspond before publishing.
Do not publish placeholder or empty notes.

Record what was actually verified. `make check` runs formatting inspection, vet, race
tests and the default Linux amd64 build. `make smoke` builds in a temporary directory
and checks local authentication, the data-plane 404 and price fingerprint against an
unreachable dummy upstream; it requires curl and jq and does not verify live quota or
real upstream requests. Inspect `make fmt` output because it lists unformatted files.
