# Notion API fixtures

API version: `2025-09-03`. Capture date: unavailable; no live workspace captures were supplied.

All files in `synthetic/` are hand-authored examples based on the wire shapes in the planning brief
(`notion-sdk-js` revision `047c67d659`), not recorded responses. They cover data-source schemas
(`status` and `select`), a filtered query with a null status,
page reads, paginated title/rich text/people reads, an empty people list, a partial user followed by a
user lookup, and status/select/rich-text PATCH responses. `incomplete.json` simulates truncation.
Tests also generate synthetic 499/500-row ties and HTTP 400/403/404 responses.

Before landing, obtain sanitized captures or a maintainer waiver, and confirm the query/filter,
pagination and option-ID PATCH wire shapes against the pinned API. For a schema property ID containing
an escape (for example `%3AabC`), retain the raw `filter_properties` query string and verify the query
returns the expected property. Capture a PATCH using the schema ID as its JSON property key and read
the page back to verify the intended option changed. The synthetic fixtures cannot settle either
encoding question. Confirm that the
`notion-cookbook` large-data-source example supports the cutoff for that version, and record the
immutable cookbook revision alongside the captures. Run
`go test ./internal/notion -run 'TestItems(ExactQuery|IncompleteQuery|PinnedCompletenessCutoff)'`
to verify the fail-closed completeness rule independently of whether Notion sends `request_status`.
