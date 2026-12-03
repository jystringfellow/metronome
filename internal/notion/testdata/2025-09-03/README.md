# Notion API fixtures

API version: `2025-09-03`. Capture date: none; all fixtures are synthetic (maintainer waiver for I92.1).

All files in `synthetic/` are hand-authored examples based on the wire shapes in the planning brief
(`notion-sdk-js` revision `047c67d659`), not recorded responses. They cover data-source schemas
(`status` and `select`), a filtered query with a null status,
page reads, paginated title/rich text/people reads, an empty people list, a partial user followed by a
user lookup, and status/select/rich-text PATCH responses. `incomplete.json` simulates truncation.
Tests also generate synthetic 499/500-row ties and HTTP 400/403/404 responses.

- `blocks-first.json` and `blocks-last.json` model `blocks.ts` at SDK revision `047c67d659`.
  `TestItemsBodyIntentAndDetails` uses them to check that paginated headings and bullets go into details but
  not intent, while paragraphs go into both.
- `relation-schema.json` models the same-source relation config from `data-sources.ts` at that revision.
  `relation-first.json` and `relation-last.json` model the paginated relation items from `pages.ts`.
  `TestItemsPageSize` uses all three; `TestItemsAfterRelation` also uses the schema.

The PATCH JSON property key uses the schema ID as returned, and `filter_properties` decodes each ID
before encoding it once in the query string. These forms are checked against the pinned SDK, not a live
workspace. Recorded captures and a live run are deferred until a test Notion integration exists.

Run
`go test ./internal/notion -run 'TestItems(ExactQuery|IncompleteQuery|PinnedCompletenessCutoff)'`
to verify the fail-closed completeness rule independently of whether Notion sends `request_status`.
`TestItemsQueryEscapedPropertyIDs` checks the exact wire encoding. Live verification of the cutoff and
pinning the `notion-cookbook` large-data-source example revision are follow-up work.
