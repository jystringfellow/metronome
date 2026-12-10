# Spec: cg-8b6f63af — Notion context relations (AB#1604021)

## Ask

Open a **draft** PR in `playlist-tech/metronome` (public repo; follow AGENTS.md "Keep it generic").

Today (main `cb1e1e5`) `internal/notion/backlog.go` `Items` reads title, intent, criteria, people, rank,
labels and the same-data-source `after` relation; `bodyText` reads the row body only when no intent
property is set. Nothing follows a relation to another database, so a backlog whose rows keep their real
detail on a linked page (row body empty) reaches the planner with only a title.

Add a generic, use-case-agnostic, **off by default** Notion source setting naming one or more relation
properties. For each, read every linked page's title and body text with the existing block reader, cap and
redact it like Details, label it with the property name and page title, and attach it where the item
already carries detail. A linked page the token cannot read is skipped with a note, not a failed sync.
Unset: behaviour and output byte-identical to today. Update CLI help and docs.

Answers: none given (no question round was needed).

## Assumptions

- AS1 Name and form: connector param `context_properties`, CLI flag `--context-properties NAME,...`
  (comma-separated, like `--ready-statuses`/`ready_statuses`), `notion.ItemsOptions` field `Context []string`.
  The single-key-to-single-flag plumbing in `connectorSource` (`internal/instance/connectors.go:480`,
  `optionalFlag(intake, strings.ReplaceAll(key, "_", "-"), params[key])` at :669-671) carries it unchanged.
  `notionOptions` (:480-481) is not alphabetical; `context_properties` is appended after `after_property`,
  so the emitted flag follows `--after-property`. Any list the builder finds that *is* sorted stays sorted.
- AS2 Placement: linked text goes into `item.Details` only (the field the item already uses for detail),
  never into `Intent`, `Title` or `Criteria`. The row's own details come first; each linked section is
  appended after them separated by a blank line (`"\n\n"`).
- AS3 Label format (exact, tests rely on it): each linked section is `[<Property>] <Title>` followed, when the
  linked body is nonempty, by `"\n\n"` and the body. `<Title>` is the linked page's title text, cleaned with
  `github.CleanDetails`, newlines collapsed to spaces, trimmed; empty becomes `Untitled`.
- AS4 Caps and redaction order:
  - at most **5** linked pages per item, counted across all named properties in the order given, then link
    order, duplicates (same page via two properties, or repeated links) read once;
  - **redact before capping**, preserving the invariant at `internal/notion/backlog.go:386`: `ItemsOptions` gains
    `Redact func(string) string`; the CLI sets it to its existing `redact` closure
    (`internal/cli/notion_items.go:136`, `redactSecrets` from `internal/cli/redact_env.go:100`, which also masks URL
    passwords). When nil, the notion package falls back to replacing `Client.Token` with `[redacted]`. Each linked
    title and body is redacted *before* any per-page cut;
  - each linked page's redacted body is then capped at **1500** runes (CapDetails-style: clean, cut on a break,
    end in `…`);
  - the item's total `Details` keeps the existing **4000**-rune cap: the CLI's redact-then-`github.CapDetails` at
    `notion_items.go:140` still applies it, matching `validDetails` in `internal/flow/commands.go:820`. Before
    reading each further linked page, if the cleaned Details already exceed 4000 runes, stop reading linked pages;
  - notes, exact text, at most one per cause per item:
    `notion:<row id> context: <n> linked pages not read; limit is 5 pages` and
    `notion:<row id> context: <n> linked pages not read; details reached 4000 runes`;
  - rationale for the PR body: 4000 is Details' existing validated ceiling, so the planner contract is unchanged;
    1500 per page lets at least two pages arrive whole and stops one long page starving the rest; 5 pages bounds
    the extra requests per row (one page GET, a title property read and the existing block reader's at most two
    full block pages, so up to about 4 per link and 20 per row).
  - cost, stated in the docs: at the worst case (499 rows x 5 links x ~4 requests) about 10,000 extra Notion
    requests per sync, which at Notion's roughly 3 requests per second with the existing 429 retry can take close to
    an hour; the setting is off by default.
- AS5 Reading a linked page: `GET pages/<id>` (decoded into the existing `page` struct, which already has
  `Properties` with `ID`/`Type`), find the one `title`-typed property, read it with `readProperty`
  (`internal/notion/client.go:248`, which already takes any page id and property), and read the body with `bodyText` (`internal/notion/backlog.go:387`), using its details
  output. Relation values are parsed as in `readAfter` (`backlog.go:457`); an invalid relation item fails the
  sync as it does for `after`.
- AS6 Unreadable: a `*StatusError` (`client.go:50`) with `Code` 403 or 404 from any request about a linked
  page, or a linked page with `in_trash: true`, is skipped with one line on `notes`:
  `notion:<row id> context notion:<linked id> via "<Property>" skipped: HTTP <code>` for a 403/404, or
  `notion:<row id> context notion:<linked id> via "<Property>" skipped: in trash` (exact text; not the
  `StatusError.Error()` string). Every other error (incomplete pagination, invalid payloads,
  5xx, transport) still fails intake, keeping "incomplete is never clean". Notes already pass through
  `notionOutput` token redaction (`notion_items.go:153`).
- AS7 Validation: each named property must exist in the row data source's schema and be of type `relation`
  via `schema.property(name, "relation")` (`client.go:169`); unlike `after`, no data-source check. Empty
  entries are a usage error in the CLI and a resolve error in `connectorSource` (same style as
  `ready_statuses`/`done_statuses` at connectors.go:657-662).
- AS8 Unset (`Context` empty): no extra requests and no change to any item or note; existing tests stay
  unmodified and pass.
- AS9 Docs: Notion source settings are documented in `docs/intake.md` ("Built in: Notion", ~line 719-770) and
  `docs/configuration.md` (~line 1031-1035); `docs/backlog.md` does not document them and is not changed.
  AGENTS.md requires SPEC.md to describe behaviour changes, so the Notion bullet in `SPEC.md` (~line 862-871)
  gains one sentence.
- AS10 PR size: the repo states no diff-size limit; the builder applies its own platform size limit, measures
  the diff before the first push and, if over, stops and proposes a split instead of pushing.
- AS11 PR body: no PR template exists in the repo (`.github/` has only `release/` and `workflows/`). Body
  follows CONTRIBUTING.md §5 / AGENTS.md (Decisions and Open questions headings) plus the requester's rules:
  `AB#1604021`; heading exactly `## Security Impact`, exactly one ticked box "documented below", any
  "user confirms at review" line under (not in) the heading; security note: reads more Notion pages with the
  same read-only token, no writes, no new secret, linked text redacted and capped like Details. No Slack
  links; no company, team, private repo or internal names (Keep it generic). Draft on creation; never set back
  to draft afterwards and never marked ready by the builder. Code owners review; the requester merges.
- AS13 Cap counting (from round-2 review minors): pages skipped under AS6 count toward the 5-page limit (each
  attempt costs requests); the `limit is 5 pages` note counts links beyond the first 5, and the `details reached
  4000 runes` note counts those among the first 5 left unread by the length stop, so both notes can appear for one
  item; a link from a row to itself is ignored silently, as `readAfter` does (`backlog.go:462`).
- AS12 The state ask is stored sanitised (no requester contact or private names) because this repo is public.

## Repository: playlist-tech/metronome

Go module, CI on **GitHub Actions** (`.github/workflows/ci.yml`: job `test` runs `gofmt -l .`, `go vet ./...`,
`go test -race ./...` on ubuntu and macos; plus `windows`, `postgres`, `helm`, `browser` jobs). No CODEOWNERS file in the tree.

### Change

- `internal/notion/backlog.go`: add `Context []string` and `Redact func(string) string` to `ItemsOptions`; in `Items` validate each name as a
  relation (AS7) before the query; in `populate` (after the existing body/after reads) read and append linked
  sections (AS2-AS6). A small helper per linked page is fine.
- `internal/notion/client.go`: only if needed to fetch a page (`GET pages/<id>`) through `request`.
- `internal/cli/notion_items.go`: `--context-properties` flag parsed into `options.Context` with empty-entry
  rejection; set `options.Redact` to the existing token redactor (move the `redact` closure at `notion_items.go:136` above the `Items` call at :132).
- `internal/cli/cli.go`: Notion help line (~260) shows `[--context-properties NAME,...]`.
- `internal/instance/connectors.go`: `context_properties` in `notionOptions`; empty-entry check.
- Tests: `internal/notion/backlog_test.go`, `internal/cli/notion_items_test.go`,
  `internal/instance/config_test.go` (`TestNotionConnectorSource`), optionally
  `internal/cli/notion_publish_test.go:227` help assertion. Synthetic fixtures only (ids via `testID`, neutral
  names like `Example`, `acme`), inline or new files under `internal/notion/testdata/2025-09-03/synthetic/`.
- Docs: `docs/intake.md` (including the request cost), `docs/configuration.md`, `SPEC.md`.

Depends on: nothing. Single repository, so no cross-repository order.

## Requirements

- R1 (playlist-tech/metronome) `notion items --context-properties A,B` / `ItemsOptions.Context` exists and
  `context_properties` is an accepted Notion connector param resolved to `--context-properties=<value>`
  after `--after-property`; empty entries are rejected in both places.
- R2 (playlist-tech/metronome) Each named property must exist and be a `relation` (any data source); otherwise
  `Items` returns an error before querying rows and the CLI prints no backlog JSON.
- R3 (playlist-tech/metronome) For every row, each linked page's title and body (existing block reader) is
  appended to `Details` as `[<Property>] <Title>\n\n<body>` after the row's own details.
- R4 (playlist-tech/metronome) Caps hold: ≤5 linked pages per item, ≤1500 runes per linked body, reading stops
  once Details exceed 4000 runes, total Details ≤4000 runes (CLI `CapDetails`), each with the exact AS4 note;
  linked title and body are redacted (via `ItemsOptions.Redact`) before any per-page cut, so no token fragment
  can survive a cut.
- R5 (playlist-tech/metronome) A linked page answering 403/404, or in trash, is skipped with one note line and
  the sync succeeds; other errors still fail.
- R6 (playlist-tech/metronome) With the setting unset, requests, items and notes are byte-identical to today.
- R7 (playlist-tech/metronome) CLI help and `docs/intake.md`, `docs/configuration.md`, `SPEC.md` document the
  setting, its validation, caps, label format, skip behaviour and the worst-case extra request cost (AS4).
- R8 (playlist-tech/metronome) A draft PR against `main` from `code-generator/cg-8b6f63af-metronome` meets
  AS10-AS11, with the caps' rationale in the body, and all CI jobs green.

## Acceptance checks

- A1 → R3, playlist-tech/metronome, level 1: new `TestItemsContextRelation` in `internal/notion/backlog_test.go`
  (row with empty body, `Context: []string{"Spec"}` relation to another data source id, linked page with
  title `Example spec` and paragraph `Linked detail`): `go test ./internal/notion -run TestItemsContextRelation`
  passes and asserts `Details == "[Spec] Example spec\n\nLinked detail"`; a second case with row body
  details asserts the row text precedes the section.
- A2 → R5, playlist-tech/metronome, level 1: `TestItemsContextUnreadable` (one link 404, one 403, one trashed,
  one readable): `go test ./internal/notion -run TestItemsContextUnreadable` passes; err is nil, the readable
  section is present, and `notes` contains exactly the three skip lines of AS6.
- A3 → R4, playlist-tech/metronome, level 1: `TestItemsContextCaps` with subtests: (a) `pages`: 7 short links,
  exactly 5 linked pages requested and note `... 2 linked pages not read; limit is 5 pages`; (b) `body`: one body
  of 3000 runes, section body ends in `…` with ≤1500 runes; (c) `length`: row details of 3900 runes plus 3 links of
  1000-rune bodies, only the first link is read and note `... 2 linked pages not read; details reached 4000 runes`.
  `go test ./internal/notion -run TestItemsContextCaps` passes.
- A4 → R4, playlist-tech/metronome, level 1: `TestNotionItemsCLIContextRedaction` in
  `internal/cli/notion_items_test.go`: (a) the token in a linked title and body is absent from stdout and stderr;
  (b) a linked body of 1490 unbroken non-space runes followed directly by the token (so the token straddles the
  1500 cut) yields `details` containing neither the token nor any prefix of it of 8+ bytes; (c) printed `details`
  is ≤4000 runes. `go test ./internal/cli -run TestNotionItemsCLIContextRedaction` passes. A notion-package test also
  checks that `ItemsOptions.Redact` is applied before the per-page cap.
- A5 → R2, playlist-tech/metronome, level 1: `TestItemsContextRejectsInvalidProperty` (name missing; name is
  `rich_text`): `go test ./internal/notion -run TestItemsContextRejectsInvalidProperty` passes; error mentions
  the property and no `/query` request is made.
- A6 → R6, playlist-tech/metronome, level 1: `TestItemsContextUnsetUnchanged`: same fixture with and without a
  relation in the schema, `Context` unset, yields identical items/notes and no `pages/<linked>` request; and the
  unmodified existing suite passes: `go test ./internal/notion ./internal/cli ./internal/instance`.
- A7 → R1, playlist-tech/metronome, level 1: `TestNotionConnectorSource` extended so `context_properties: "Spec,Docs"`
  resolves to `--context-properties=Spec,Docs` after `--after-property=After`, and `"Spec,,Docs"` is rejected;
  CLI test that `--context-properties "A,,B"` is a usage error: `go test ./internal/instance ./internal/cli -run
  'TestNotionConnectorSource|TestNotionItemsCLI'` passes.
- A8 → R7, playlist-tech/metronome, level 1: `go run ./cmd/metronome help | grep -- --context-properties` prints
  the Notion line (or the help assertion test passes), and `grep -n context_properties docs/configuration.md`,
  `grep -n -- --context-properties docs/intake.md SPEC.md` each match.
- A9 → R8, playlist-tech/metronome, level 2: `test -z "$(gofmt -l .)" && go vet ./... && go test -race ./...`
  passes locally, and the PR's GitHub Actions `ci` jobs (`test` ubuntu/macos, `windows`, `postgres`, `helm`, `browser`) are green.
- A10 → R8, playlist-tech/metronome, level 1: PR is draft, body contains `AB#1604021`, a line exactly
  `## Security Impact`, exactly one ticked box ("documented below"), the caps rationale, Decisions and Open
  questions headings, no Slack links and no private names; `git diff --stat origin/main` measured before first
  push is within the size limit.

## Out of scope

- Sharing the Notion integration with any linked database (operator action).
- The downstream deployment pin bump for this release.
- Any runtime `source set` on a live instance.
- Feeding linked text into Intent, Title or Criteria; following relations recursively; reading nested blocks.
