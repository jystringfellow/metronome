# Sign in to a hosted Metronome

Authentication is off by default. To enable it, register a public OAuth client with your OIDC provider
and enable the device authorization and refresh grants. Configure an audience for Metronome and arrange
for the provider to include a stable, unique, provider-controlled actor claim in the JWT. Choose
`access_token` (the default) or `id_token` according to which JWT carries the configured audience and
actor claim. Request the scopes your provider needs; `offline_access` commonly enables refresh.

Set `auth` in [the instance file](configuration.md) or pass flags to `serve`:

```sh
metronome serve --auth-issuer https://issuer.example --auth-audience metronome \
  --auth-client-id example-cli --auth-actor-claim preferred_username
metronome login --server https://metronome.example.com
metronome board
metronome logout --server https://metronome.example.com
```

`login --server URL` (or `--server URL login`) remembers that server as the default once sign-in succeeds,
so later commands such as `metronome board` use it without `--server`. The default is stored in
`metronome/defaults.json` under the user config directory. `--server` and `METRONOME_URL` still override it,
in that order; signing in to another server with `--server` replaces it. A login that takes its server
only from `METRONOME_URL` leaves the saved default unchanged. `logout` does not clear it.

By default, existing `client_id`-only servers use device sign-in: `login` prints the
verification link and code and tries to open the base link. With the instance-file setting
`auth.cli_sign_in: "code"`, `login` opens the browser for authorization code + PKCE S256
sign-in with no code to type. It binds only `127.0.0.1` on an ephemeral port and redirects to
`http://127.0.0.1:<port>/callback`. It checks state, the optional issuer response parameter,
and the ID token's nonce before confirming the API identity and storing credentials. The
first valid-state callback receives a static page containing no codes or tokens; the listener
closes before token exchange. Unrelated paths, non-GET requests and invalid state do not
complete sign-in. Ctrl-C, cancellation and the five-minute timeout close the listener too.

Code sign-in reuses `auth.client_id`, or set `auth.cli_code_client_id` to a separate public
client (setting it without `cli_sign_in` also selects code). Register the code client with
standard authorization code flow enabled, **PKCE S256 required**, no client secret, and
loopback redirect URIs accepting **any port** on `127.0.0.1` with path `/callback`.
Keep the **device authorization grant enabled on `auth.client_id`** for `--no-browser` and
fallback, even when using a separate code client. Both clients need refresh enabled if desired.
Effective code scopes must include `openid`; configured `offline_access` is preserved for CLI
code requests, while board redirect requests omit it. Configure the selected API bearer
(`cli_token`) with the service audience and actor claim. If using `id_token`, the code client's
ID must match the service audience. The code client may equal `client_id` or `audience`, but
must differ from the board client, whose tokens are excluded from API bearers.

`/v1/auth/config` advertises `cli_sign_in` (`device` or `code`) and the effective
`cli_code_client_id` for code flow. The board client remains private. Without `--no-browser`,
fresh sign-in falls back to device flow with one reason line when an older server omits these
fields, a current server selects device, the code client or usable authorization endpoint is
missing, the listener cannot bind, or browser launch fails synchronously. This includes an
unsupported OS, Linux without `DISPLAY`/`WAYLAND_DISPLAY`, a missing launcher/start failure,
an unsafe authorization URL, or a failed browser opener. Launcher diagnostics are never printed,
and a failed launch is not attempted again during device fallback. Other fallback cases can
still open the device verification page. `--no-browser` selects device flow directly without
a fallback notice or launch; use it on a machine without a browser or to sign in on another device.
Successful cached refresh stays silent and does not launch a browser.

The CLI uses `open` on macOS and `xdg-open` on Linux, strips credentials from the child
environment and discards launcher output. Once the launcher starts, an asynchronous nonzero exit
cannot trigger fallback: the CLI prints a secret-free waiting hint mentioning Ctrl-C and
`--no-browser`, **without the authorization URL**, then waits for the callback, cancellation or
timeout. Consent denial and ID-token verification errors end sign-in rather than falling back.

Invalid server-advertised hint settings also trigger device fallback with a validation reason.
The device page can still open because no authorization launch was attempted; unsafe authorization
URLs suppress browser launch. A sign-in deadline reports that sign-in timed out.

Optionally set instance-file `auth.idp_hint` to select an upstream identity provider for both
CLI code sign-in and board redirect sign-in (interactive and silent). Issuer paths ending in
`/realms/<realm>` (including `/auth/realms/<realm>`) default to `kc_idp_hint`. Other issuers
require `auth.idp_hint_param`, such as `domain_hint`; Keycloak can also override the name.
Hints must not be blank or contain controls. A parameter without a hint, an invalid query parameter
name, or an OAuth-owned name (`response_type`, `response_mode`, `client_id`, `redirect_uri`, `scope`,
`state`, `nonce`, `code_challenge`, `code_challenge_method`, `prompt`, `code_verifier`, `client_secret`,
`request`, `request_uri`, `id_token_hint`, `login_hint`, `claims`) is rejected. With no hint, nothing is sent. Configured hints and their resolved parameter name
are public in `/v1/auth/config`; do not put secrets in them.

An optional actor domain strips a matching `@domain` suffix (case-insensitive), refusing other domains.
With `auth.require_email_verified: true`, the verified JWT must contain the literal JSON boolean
`email_verified: true`; missing claims, `false`, strings, and other types are refused. This applies to
CLI bearer verification and board sign-in.
Verify that the provider includes the claim in the JWT Metronome actually verifies. [Slack delivery,
decisions and diagnostics](slack.md) require this setting and `actor_claim: "email"`, and separately
check Slack's own confirmation field. An auth-off instance cannot send notices or accept Slack decisions.

Actor storage and authorization matching are exact, including case. OIDC mapping lowercases ASCII
`A`–`Z` in bare email-shaped actor claims before optional domain stripping, including claims such as
`preferred_username`. Bare email-shaped selected actor claims must be unique without regard to
ASCII case. On a provider with case-sensitive usernames, choosing an email-shaped
`preferred_username` could otherwise merge two distinct accounts into one actor. Select a claim
whose uniqueness satisfies this requirement. Non-email usernames retain their case. Azure Boards
and Notion intake apply
the same normalization to provider-derived bare email owners (for Azure Boards, `uniqueName` or its
`displayName` fallback; for Notion, `--owner-property`). Non-ASCII
characters are preserved, and non-email identities and explicit `--owner` values pass through unchanged.
With `actor_claim: email`, `require_email_verified: true` and empty `actor_domain`, a provider assignment
`Pat.Lee@example.com` becomes owner `pat.lee@example.com`, matching either a lowercase or mixed-case
verified email claim after mapping.
This grants no additional approval authority. A nonempty `actor_domain` strips the suffix from the
OIDC actor while intake keeps the full email: configure matching identity formats explicitly.
Raw mixed-case actors still fail Slack validation as `invalid-actor`.

Existing mixed-case items have no blanket migration. For Azure Boards and Notion, authorized intake
updates changed explicit source owners on listed open items (Ready, Shelved, Planning, Executing,
AwaitingRelease and Releasing), moving the approver and eligible open asks addressed to the old owner.
After a manual or driver transfer, while the owner differs from the exact current source spelling,
a report equal to the normalized last source owner updates only `SourceOwner`; it preserves the
transferred owner, ownership flags, approver and asks. A genuinely different source
owner still wins. Incoming still-defaulted reports and unlisted items do not migrate ownership;
unauthorized intake keeps the existing owner. Replay does not rewrite old logs. A lowercase caller who
does not exactly match a stored mixed-case owner cannot transfer it based on case similarity: an instance operator must run
`metronome owner ITEM WHO`, or authorized intake must report the changed explicit source owner.

If an operator transfers an item back to the exact current mixed-case `SourceOwner` spelling
before intake normalizes it, `SetOwner` retains that exact input. The next authorized lowercase
source report uses `item_owner_changed`: it updates `Owner`, `SourceOwner`, the old-owner approver
and eligible open asks, restores `OwnerFromSource=true`, and preserves `OwnerDriven`. After a manual
transfer with `OwnerDriven=false`, this allows a later eligible `owner_on_claim: driver` transfer;
a prior driver transfer remains consumed. A different explicit spelling is preserved. Once
`SourceOwner` is already lowercase, a later manual transfer to the old mixed-case spelling is left
alone by an unchanged source report. This boundary uses the current `SourceOwner`, not its history.

This mapping change can break exact matches to existing mixed-case configured owners, operators,
members, collaborators, approvers and `run_as`. Align those identities with the lowercase mapped actor
through supported configuration and management commands; they are not automatically rewritten.
When `run_as` represents a signed-in identity, it must exactly match the lowercased sign-in after
optional `actor_domain` stripping. With authentication off, `METRONOME_ACTOR` and `--as` remain exact and must use the intended lowercase
spelling for normalized owners. See [upgrade guidance](operations.md#email-owner-and-oidc-upgrade).

The signed-in actor replaces the `$USER` fallback. An explicit `--as` or `METRONOME_ACTOR` must match.
The event feed records the verified issuer and subject alongside the actor for authenticated writes.
Assigning an item records the signed-in actor as the assigner, with their verified issuer and subject.
[Personal notification rules](notify.md#personal-rules) also require verified sign-in, including to
share, unshare, list shared rules or copy them. The mapped actor owns the rule; actor headers and
run tokens are not sign-ins.

Metronome checks the signature (RS256 or ES256), issuer, audience and expiry, allowing 60 seconds of
clock skew. It refreshes signing keys after an hour and rate-limits refreshes on an unknown key to one
per 30 seconds. A missing or invalid token gets 401, an actor mismatch gets 403, and unavailable signing
keys get 503. Probes and static board assets, including configured `/brand/*` files, stay open.
`anonymous_reads` also makes board, events and
workstream reads public to anyone who can reach the API, including audit subjects in the events feed.
A supplied bearer must still be valid. Leave anonymous reads disabled unless that data should be
visible or an authenticating proxy and network controls restrict all access to those routes.

[Proposed actions](proposals.md) require a verified OIDC identity. The CLI and other direct API clients
use a bearer; board sessions can read, confirm, and decline individual proposals. With OIDC enabled,
missing or invalid credentials return 401; with authentication off, through trusted local transport, or
with a valid run token, these routes return 403. The actor header is not proof of identity. Confirmation
compares the verified actor name to the pinned addressee, so the
actor claim must be stable, unique across accepted issuers, and provider-controlled. A bot signed in with
its own identity can still answer asks directly where the direct command permits it.
The CLI previews the pinned target and asks before posting (unless you pass `--yes`), and refuses to
confirm redacted records.

Only a verified proposer or addressee sees private proposal text and arguments in `/v1/events`.
Anonymous readers and signed-in non-parties, including operators, see redacted proposal and confirmation
result data. Actor, issuer and subject remain visible to readers of the feed. See
[proposal audit visibility](proposals.md#audit-events) for where confirmed answers can still appear.

The CLI stores tokens per server in `metronome/credentials` under the user's configuration directory,
with mode 0600. Login silently refreshes with the cached client ID while it still matches either
configured CLI client, even after device fallback or when selecting `--no-browser`. Other CLI commands
refresh near expiry; if refresh fails, run `login` again. `logout` deletes the local cache but does not revoke tokens at the provider. For CI, supply a bearer in `METRONOME_TOKEN`
instead; it takes precedence over the cache. Use HTTPS (HTTP is only accepted on loopback).

Behind an ingress that already signs users in, let bearer requests through to Metronome unchanged, or
exclude the relevant API paths from the proxy's browser redirect. Allow `/v1/auth/config` through for
CLI and board sign-in. Metronome validates bearers itself and does not trust proxy identity headers or proxy cookies.

## Board sign-in

Set `auth.board_origin` to the board's exact public origin (for example `https://board.example.com`,
with a lowercase host, no trailing slash, and no explicit default port) and configure the OIDC
`client_id` for device sign-in. With no board origin, the session endpoints are unavailable and the board's
existing read authentication is unchanged.
After an unauthenticated `GET /v1/whoami` (`401`), the board reads `GET /v1/auth/config` (normally once
per page, with a fresh read for restart recovery) and offers **Sign in** only if `browser_sessions` is true. That field is true only when OIDC auth is on
and `board_origin` is set; `/v1/auth/config` is unavailable when auth is off. With auth off or a proxy
bearer, the board stays read-only and uses local Me for Mine.

The board sign-in API uses device codes. `POST /v1/session/start` returns the verification URL and user
code. After signing in at the issuer, poll `POST /v1/session/poll` at the returned interval until it
returns the signed-in identity (`202` means still pending). Each request carries the pending cookie
issued by start. The service checks issuer, audience, actor domain and required email verification.
`auth.board_sign_in` defaults to `anyone`: every verified person can sign in, including active collaborators
and people without a workstream role. This widens board read access to verified people within `actor_domain`.
Set `auth.board_sign_in: roles` to retain operator/current workstream-owner admission and role-loss logout;
combine it with `workstream_creation: operators` for the previous restricted behavior. A session proves
identity; the engine permission matrix still decides every action. A proxy identity alone grants no session.
The board shows the user code, verification URL, and a complete verification link only when the issuer
provides one. After sign-in, Me shows the session actor. Mine includes workstreams the actor owns even
with zero personal items, as well as workstreams with matching items. Mine matches item cards and counts
against the exact item owner or assigned runner. It does not use aliases or count items merely assigned by the actor.

Sessions are capped at 16 per mapped actor and 1024 per replica. New sign-in replaces that actor's
soonest-expiring session at the per-actor cap. Expired sessions are removed first; at global capacity,
unroled sessions are evicted before operators, active workstream owners and active collaborators.
An unroled arrival receives 429 if every slot belongs to a role holder; a role holder can replace the
soonest-expiring role-holder session as a last resort. Failed admission preserves existing live sessions.
The 429 refusal also applies when replacing a live session presented at sign-in start or completion;
presenting that cookie does not free a reserved slot. Expired sessions are reclaimed before this check.

Signed-in people can create a workstream with `POST /v1/workstreams` (`{"name":"example"}`), becoming
its owner, unless `workstream_creation: operators` restricts creation. Owners/operators can view, add and
remove collaborators in the selected workstream through `/v1/workstreams/{name}/collaborators/add|remove`
with `{"actor":"sam"}`, and add and remove owners through `/v1/workstreams/{name}/owners/add|remove` with the
same body and the same owner-or-operator check. A board session cannot remove a workstream's last owner:
`/owners/remove` from a board session returns 409 `cannot remove the last owner; make someone else an owner
first`, and `/owners/add` from a board session refuses a service actor, any workstream's `run_as` or an
unsafe identity with the same 400 message a collaborator add returns. Bearer and CLI callers keep the
existing owner rules, which allow both. Active collaborators can answer ordinary asks there; release sign-off retains
its item-owner check. `/v1/whoami` and device completion report `operator` and `can_create_workstream`.
Idempotency keys bind the workstream target too. UI controls are advisory; current engine checks apply.

On the board, people allowed to create a workstream see **New workstream** in the rail, which opens a
dialog for the name. The selected workstream's header shows a people summary with owner and collaborator
counts; nothing about people sits above the board. For owners and operators the summary also shows the
number of pending access requests and opens **Manage people**; for anyone else it opens the same list
read-only. The dialog lists owners first, then collaborators and members, once each, and marks the
signed-in person "(you)". Owners and operators can:

- add a person as a collaborator or an owner. The field suggests known people as you type and also
  accepts a full address;
- switch a person between Owner and Collaborator with the row's role selector. Promoting sends
  `/owners/add` then `/collaborators/remove` and is not undone if the second request is refused;
  demoting sends `/collaborators/add` then `/owners/remove`, and if the second is refused undoes the
  first only when it granted the collaborator role;
- remove a person with **Remove…** and a confirm step;
- approve a pending request with the role to grant, or decline it with an optional reason.

The last owner's role selector and remove control are disabled, and the dialog says why. The dialog tells
owners that instance operators can also manage the workstream, but does not list operators, and role
changes never change operator membership, which comes only from the instance configuration. Successful
changes show a short confirmation; refusals show the server's reason in the dialog. When a change's
result cannot be confirmed because of a network error, the control offers a retry that resends the same
request ID. Archived workstreams
show the list without edit controls.

People suggestions come from `GET /v1/workstreams/{name}/people/suggestions?q=TEXT`, which returns
`{"people":["sam"]}`: up to 10 people whose identity contains the text, case-insensitively, with prefix
matches first. Known people are owners, collaborators and members of any workstream and the actors on
recorded events, which workstream reads and the event feed already show to the caller. Suggestions leave
out people who already hold a role on that workstream and identities a collaborator add would refuse
(service actors, any workstream's `run_as`, unsafe identities). The route is read-only, requires an owner
or operator of the workstream, refuses run tokens, and is available to board sessions.

A signed-in person with no role on the selected workstream sees **Request access** in the workstream
header with an optional message, then **Request pending** with **Withdraw**, then the decided outcome
(declined with the reason, or withdrawn) with **Request access** again. A requester never sees controls
to decide their own request. The shared board view lists who has asked and how many requests are pending,
never their text. See [Collaborator access requests](#collaborator-access-requests).

The instance-file `auth.board_sign_in: anyone|roles` is admission policy. The existing public
`/v1/auth/config` field `board_sign_in: device|redirect` describes the browser flow, not admission.

A replica holds at most 64 pending flows, with at most 4 per client IP, including flows in discovery
or finished but not yet collected. `POST /v1/session/start` returns `429` at either cap; rate-limit that
route at the ingress as well. A pending flow expires at the earliest of the issuer's deadline, the
configured `auth.board_sign_in_timeout` measured from registration (15 minutes by default), or idle
time of the greater of 60 seconds or three times the current issuer interval, including `slow_down`.
Only polls of a live unfinished flow renew its idle deadline. Start reports the lesser of the issuer's
lifetime and the whole seconds left under the configured timeout.

By default the direct peer's IP is the client key. For a proxy deployment, list only proxy CIDRs that
reliably supply a sanitized, ordered `X-Forwarded-For` chain in `auth.trusted_proxies`. Strip or overwrite
client-supplied forwarding data at the trust boundary and preserve hop order through trusted proxies.
Metronome only reads the chain from a listed direct peer. It scans from right to left, skips trusted hops,
and takes the first untrusted IP. An invalid hop encountered during that walk, an absent header, or an
all-trusted chain falls back to the direct peer. `Forwarded` is ignored. If an untrusted caller can affect
the selected hop, one client can spread across buckets; if requests key on a shared proxy, all clients
can share a single bucket of 4. Forwarded IPs affect only rate-limit keying, never identity, authorization
or origin checks. For app-facing peer configuration and staging verification in a mesh, see
[Service mesh ingress and sidecar](kubernetes.md#service-mesh-ingress-and-sidecar).

The resulting cookie is `HttpOnly`, `SameSite=Strict` and scoped to `/`. An HTTPS `board_origin` gives
it the `__Host-` prefix and `Secure` even if the proxy terminates TLS. The session ends at the token's
expiry; only in `roles` mode does losing the last operator/active-owner role end it on the next request. By
default sessions use one replica's memory, so a restart or standby takeover requires another sign-in; with
[durable sessions](#durable-sessions) they are kept in the event store's database instead. Pending device
flows never transfer between replicas. Overlapping rollout does not promise seamless browser
authentication: a request may reach a replica that has neither its cookie session nor pending device
flow, and the user may need to sign in again. Standby holds external requests before authentication
through replay, configuration and owner seeding; timeout or failed startup returns 503 with
`Retry-After: 1`, while health/readiness probes remain accessible. No refresh token is kept. `POST
/v1/session/sign-out` ends the local session without revoking the provider token.
A successful re-sign-in replaces all existing local sessions identified by session cookies on the
completing poll or redirect callback. Pending, expired, denied or ineligible attempts leave those sessions intact.
The board pauses updates when `session_expires` is reached, when a request returns `401`, or when the server
revokes the session. Signing in again resumes polling without reloading. **Sign out** removes board actions
and restores local Me wherever anonymous reads are allowed.

Sessions can read `/v1/whoami`, `/v1/board`, `/v1/events`, `/v1/workstreams` and individual proposals at
`/v1/proposals/{id}` subject to proposal visibility. Only the addressee can confirm or decline a pending
proposal using a board session. Sessions can also approve or
send back plans, assign or unassign items, answer flags, and revise criteria as the item owner, subject to
existing command permissions. Criteria revisions use `POST /v1/criteria/revise` with the same Origin,
board marker and actor matching rules.
Session POSTs and sign-in endpoints require `X-Metronome-Board: 1` and an `Origin` equal to
`auth.board_origin`; don't send `Authorization` with them. A cookie alone does not authorize an
unmarked POST. Approval takes the `proposal_revision` shown in the board's `proposals` object. An old
revision conflicts; the owner or approver can repeat the same approval and tier without writing events.
The board confirms the displayed predicted tier; overriding the tier stays in the CLI. The item dialog
shows server refusals and does not change the board optimistically.
On event-writing actions, `Idempotency-Key` is bound to the signed-in identity, command and arguments.
A matching retry returns the previous events; reusing the key for a different action or identity conflicts.

Forward `Cookie`, `Origin`, `X-Metronome-Board` and `Authorization` unchanged on `/v1/`. Metronome
does not trust proxy identity or forwarded-origin headers, and refuses an actor header that conflicts
with a board write's signed-in actor. See [Kubernetes](kubernetes.md#authenticating-proxy-and-ingress).
Roll out to staging first. To roll back, remove `auth.board_sign_in`, `auth.board_origin`, `auth.board_sign_in_timeout` and
`auth.trusted_proxies`, restart, and verify `/v1/session/*` returns `404` and the board and CLI still
use the configured read mode, with no browser sign-in or actions.

### Redirect sign-in

`auth.board_client_id` and `auth.board_auto_sign_in` add a same-tab browser sign-in: an authorization code
flow with PKCE (S256) for a public client. Both are instance-file only, with no serve flags.

Register a separate public client at the issuer for the board, with PKCE S256, no client secret, the
redirect URI `<board_origin>/v1/session/callback` exactly, and the `openid` scope. Set its ID as
`board_client_id`; it must differ from `audience` and from `client_id`, needs `board_origin` and needs
`openid` in the effective `scopes` (the default scopes include it). `client_id` stays optional with
`board_client_id`, but the CLI still needs it. `board_auto_sign_in: true` (requires `board_client_id`)
allows silent starts with `prompt=none`.

With `board_client_id` set, `/v1/auth/config` reports `"board_sign_in": "redirect"` (and
`"board_auto_sign_in": true` when enabled); without it, browser sessions report `"board_sign_in": "device"`.
`POST /v1/session/start` takes an optional JSON body `{"return_to": "/items/I1", "silent": false}` and
returns `authorization_url` and `expires_in`; send the browser to that URL in the same tab. The issuer
redirects back to `GET /v1/session/callback`, which signs the browser in and redirects `303` to
`return_to`. `POST /v1/session/poll` returns `404` in this mode. Each start sets its own
`SameSite=Lax` pending cookie named `metronome-redirect-<suffix>` (with `__Host-` on HTTPS) that lives as
long as the flow: `auth.board_sign_in_timeout` for an interactive flow, 60 seconds for a silent one. The
callback expires it once matched. Starting an interactive sign-in again replaces the interactive flows
whose cookies the browser presents. Redirect flows count against the same 64 and 4-per-client caps.

The callback answers a failed interactive sign-in with a short HTML page linking back to `return_to`, and
a failed silent sign-in with a quiet `303` to `return_to`, so the board stays read-only. It never shows the
issuer's error description, code or tokens. A callback that matches no live flow and cookie redirects to
`/` and changes nothing. More than 20 callbacks per client per minute, a callback carrying
`Authorization`, a non-GET callback and a callback during startup get an HTML `429`, `400`, `405` or
`503`. The callback limit uses the same client key as the start caps, including `trusted_proxies`, so
clients behind one NAT share it.

With `cli_token: id_token` the board identity comes from the ID token. With `access_token` it comes from
the access token, checked as an API bearer, which must share the ID token's `iss` and `sub`; the session
ends at the earlier expiry. Setting `board_client_id` also makes the API refuse any bearer whose `aud`
names the board client, so a board ID token can never be used against the API; check that the issuer's
API access tokens do not include the board client in `aud` before enabling it.

Pending flows live in one replica's memory, and so do sessions unless [durable sessions](#durable-sessions)
are on. A forwarding standby (Kubernetes `standby.replicas: 2`) forwards `/v1/session/start` and
`/v1/session/callback` to the writer, so a browser reaches the same process and no sticky routing is needed.
Without durable sessions, a restart or writer takeover requires another sign-in. Forward `Cookie`
unchanged on the callback and keep its query string intact.

On the board, Sign in then takes the browser to the issuer in the same tab and brings it back to the page
and query it started from, signed in. The button stays disabled as "Signing in…" while the browser leaves,
and no device code is shown. Until the board has read `/v1/auth/config` it does not know the sign-in mode:
Sign in waits for that read, retries it if it failed, and shows a retryable error rather than guessing.
If the browser blocks or cancels the navigation to the issuer, the button stays "Signing in…" until the
page is reloaded; a reload recovers.

With `board_auto_sign_in: true`, opening the board signed out tries a silent sign-in once. If the issuer
session is live and the person passes the configured board admission policy, the board signs in without a click;
otherwise it quietly shows the read-only board (or the sign-in-required view when anonymous reads are off)
with a Sign in button. Each browser tab remembers in `sessionStorage` that it tried, and also that its user
signed out or that its session expired or was revoked. Nothing clears these suppression markers, including
manual sign-in; a new tab starts fresh. Explicit Sign out permanently prevents silent sign-in in that tab.
This suppression applies only to the current tab: another tab that shares the session cookie and was
hidden when Sign out occurred can sign in silently again after a server restart.
If storage reads or writes fail, silent sign-in is refused.

There is one bounded exception for a server restart or standby takeover. With authentication enabled,
`GET /v1/auth/config` publishes a random, non-secret, 128-bit `instance_id` generated for each API Service.
It stays stable through startup into readiness. Board-session `GET /v1/whoami` and device completion include the same ID;
bearer and auth-off identities omit it. A tab entering a board
session records its whoami ID and `session_expires` together in `metronome.session_instance`, without an
extra config read. Missing or invalid identity metadata invalidates earlier evidence.

On a server `401`, an open session (or a tab reloaded before polling) consumes that record and re-fetches
config with a new read, sharing only another pending recovery read rather than an ordinary read already
in flight. Only an unexpired record and a successful fresh response with a different nonempty instance ID
permit a silent retry, with redirect mode and auto sign-in still enabled and no explicit sign-out.
Expiry is compared with the fresh server Date, falling back to the client's known server clock offset.
The tab writes and reads back both its suppression flag and a permanent
`metronome.auto_sign_in_retry:<id>` marker before posting; each instance can be retried at most once,
including when replicas flap. Missing evidence, malformed storage, storage refusal or config failure
refuses recovery. The board briefly shows Sign-in required while checking, before a successful silent
redirect. Manual Sign in remains available and cancels the check; Sign out cancels it before its request.
A failed attempt leaves Sign in available and cannot loop across reloads.

A changed ID indicates a process change only: it cannot distinguish a restart from unobserved revocation.
The callback still verifies tokens, expiry and the configured board admission policy before granting
access. An actor revoked before a restart may cause one attempt, but cannot acquire a session through it.
Same-instance expiry or revocation, local expiry timers, `403` and ambiguous session-check failures consume
the evidence without recovery; a later restart or reload does not revive it. A discarded tab carrying a
recorded expired session also refuses recovery. Historical tabs without recorded session evidence retain
the initial-attempt behavior if they have no suppression flag. This does not provide durable sessions,
global logout or issuer logout. If the browser blocks a silent attempt's navigation, reload restores the
controls without another attempt.

With `cli_token: id_token`, a board session ends when the ID token expires, so an issuer with short-lived
ID tokens gives short board sessions.

> **Warning:** board Sign out ends the Metronome session only. The issuer session stays alive, so with
> `board_auto_sign_in` a new tab signs the same person in again without asking. Do not enable
> `board_auto_sign_in` where people share a device or browser profile.

To roll back to device sign-in, remove `auth.board_auto_sign_in` and `auth.board_client_id`, keep or add
`auth.client_id`, restart, and check that `/v1/auth/config` reports `"board_sign_in": "device"` and that
`POST /v1/session/start` returns a device `user_code`. Without a `client_id`, remove `auth.board_origin`
as well and verify `/v1/session/*` returns `404`.

### Durable sessions

Set the instance-file-only `auth.board_durable_sessions: true` (it requires `board_origin`) to keep board
sessions in the event store's database, SQLite or PostgreSQL, instead of the serving process's memory. A
session then survives a restart and a PostgreSQL standby takeover and is honoured by the new writer.
Pending device and redirect sign-ins still live in one replica's memory and do not transfer.
`auth.board_session_max_lifetime` (default `24h`, whole seconds from `1m` to `720h`, only with
`board_durable_sessions: true`) bounds each session from sign-in. A session ends at the earlier of that
bound and the token's expiry, unless the provider returns a refresh token (below).

When the provider returns a refresh token in either sign-in mode, the board seals it, the token endpoint,
the token expiry and lifetime in the envelope, and fixes the row's `Expires` at sign-in plus
`board_session_max_lifetime`. `Expires` never slides on refresh, so the page's session timer needs no
resync; the envelope's `TokenExpires` is the separate, shorter clock of the current token. Redirect sign-in
sends the shared `auth.scopes` and keeps `offline_access` only when durable sessions are on. Shortly before
`TokenExpires` the next request refreshes the session once per session, outside any lock and detached from
the request. With `cli_token: id_token` the refresh must return an ID token whose verified issuer, subject
and actor equal the stored ones (redirect mode checks it as a code-flow ID token without a nonce; device
mode verifies it as an API token); with `access_token` identity comes only from the refreshed access
token and any ID token is ignored. `TokenExpires` becomes the lesser of that token's expiry and `Expires`.
The rotated refresh token is saved with a conditional update, so a refresh that finishes after sign-out,
eviction or a newer refresh cannot restore or overwrite the row, and the caller is signed out.

The provider's refresh-token and SSO session lifetimes take effect through refresh rejection: `invalid_grant`,
any other 4xx or a token that fails verification deletes the session and returns `401`. A transient failure
(`server_error`, `temporarily_unavailable`, HTTP 5xx or 429, or a network error) keeps the session and
serves it until `TokenExpires`; after that requests return `503` without clearing the cookie, and later
requests retry. Set `board_session_max_lifetime` to at least the provider's SSO session length, or users
are signed out by the board before the provider would, and configure the SSO session and refresh-token
lifetimes at the provider (for example the realm's SSO Session Max and Offline Session settings).
On shutdown or handover the server cancels refreshes that are waiting on the provider and waits for the
rest to finish saving before it releases the writer.

Each row is keyed by the SHA-256 hash of the session ID, never the ID itself, and holds the actor, the
expiry and an envelope sealed with AES-256-GCM under a fresh 12-byte random nonce. The envelope carries a
version byte (`1`) and records the issuer, subject, sign-in mode (`device` or `redirect`), that mode's client
ID (`board_client_id` for redirect, `client_id` for device), the token's expiry and lifetime; its refresh fields
stay empty. The sealing binds the version, key hash, actor, expiry and generation, so a sealed value copied
to another row does not open. Every read checks the sealed issuer, mode and active-mode client ID against
the current configuration. A change to any of them, an envelope this release cannot read, or a key that no
longer opens it deletes the row, clears the cookie and returns `401`; the person signs in again.

Supply a 32-byte key encoded as standard base64, for example the output of `openssl rand -base64 32`, in
exactly one of `METRONOME_BOARD_SESSION_KEY`, `METRONOME_BOARD_SESSION_KEY_FILE` (a path the server reads
at startup) or `--secret-file METRONOME_BOARD_SESSION_KEY` with `METRONOME_BOARD_SESSION_KEY_FILE` naming
the mounted file. Surrounding whitespace is ignored. `serve` and `metronome config check` refuse to start
with durable sessions on and no valid key, and refuse `METRONOME_BOARD_SESSION_KEY` and
`METRONOME_BOARD_SESSION_KEY_FILE` set together. `--secret-files-only` refuses the direct variable and
accepts either file form. The key, its file contents and its path are redacted from diagnostics, and
neither variable reaches child processes. Never put the key in the instance file or the event log.

To rotate the key, change it and restart. Rows sealed with the old key fail to open, so every board
session ends with `401` on its next request, without a crash. A database backup also holds the session
rows: restoring it revives the sessions it contains, until they expire or the key is rotated. Rotate the
key after restoring a backup taken from a deployment you no longer trust.

Each actor keeps at most 16 sessions and a server at most 1,024, whether durable sessions are on or off.
A new sign-in beyond either cap evicts the soonest-expiring session first, breaking ties by the lowest key
hash. A store error while reading a session, signing out or installing a new session returns `503` without
changing the session cookie; a device sign-in whose install fails keeps its approved pending flow, so the board's next poll can complete it. The board treats a `503` as temporary and keeps polling. Expired rows are
deleted on the serve tick. With durable sessions off, `serve` deletes any stored rows at startup.

To roll back, remove `auth.board_durable_sessions` and `auth.board_session_max_lifetime` and restart. The
stored sessions are deleted and everyone signs in again; then remove the key. PostgreSQL privileges for
the `board_sessions` table are in [operations](operations.md).

## Workstream management

Only owners and configured operators can change owners, collaborators, runtime members, stored intake sources or stored dispatchers.
Collaborator management keeps that role check with auth off. In sign-in mode active collaborators
can contribute on their workstream, subject to the permission matrix below.
`workstream_creation: anyone` is the default and preserves creation by any caller without a run token.
Explicit `workstream_creation: operators` restricts creation to operators, with startup configuration
exempt. It remains enforced with auth off, but is not a security control there because
`X-Metronome-Actor` is self-asserted.

`GET /v1/workstreams/{name}/collaborators` exposes active collaborators with owners' read visibility
and no owner check. Board and workstream aggregate reads also include them, including anonymous reads
when enabled. Dedicated GET requires sign-in in OIDC mode, as owners do. POST `/collaborators/add` and
`/collaborators/remove` under that path accept `{"actor":"sam"}` and require an owner or operator.
Add refuses service actors, any workstream's run_as and unsafe identities. Remove validates format and
redaction safety but permits collided recorded identities. Active eligibility is recomputed against
current config and run_as state; removal is durable even for a one-time file seed.

### Collaborator access requests

A verified person with no role on a workstream can request collaborator access with
`POST /v1/workstreams/{name}/access/request` and an optional `{"message":"..."}` of at most 500 bytes.
Messages holding a run token or GitHub credential are refused. The request is one ask addressed to the
workstream's owners and answerable by them and instance operators; a second request while one is pending
changes nothing. `POST /v1/workstreams/{name}/access/{id}/approve` adds the requester as a collaborator
through the collaborator command and closes the ask; `/decline` closes it with an optional
`{"reason":"..."}`; the requester can `/withdraw` a pending request. Only owners and operators decide, a
requester can never decide their own request, and run tokens can neither file nor decide one.
Each person may hold one pending request per workstream and 3 overall; a workstream holds at most 20
pending requests; a declined person may ask that workstream again after 24 hours.
`GET /v1/workstreams/{name}/access` lists every request for owners and operators and only the caller's
own for anyone else. In the event feed, access messages and reasons are visible only to the requester
and the deciders. The CLI is `metronome workstream access list|request|withdraw|approve|decline`.
Run tokens cannot manage them, even for an owning claimant. OIDC attributes writes to the verified actor
and rejects a conflicting `X-Metronome-Actor` header. Listing managed definitions requires sign-in in OIDC
mode, even with anonymous board reads enabled.

File members and runtime-added RuntimeMembers grant no permissions or driver eligibility. Active
collaborators replace them for the opt-in [driver rule](#ownership-on-claim).
With `anonymous_reads`, `/v1/board` and `/v1/workstreams` show the union of file and runtime members,
including inactive entries. The separate member management routes (`GET /members`, `POST /members/add`
and `POST /members/remove` under the workstream path) require OIDC sign-in in sign-in mode, not a board
session or run token. A runtime removal does not erase a member from the instance file. See
[workstream configuration](configuration.md#file-contract) for removal and collision behavior.

With auth off there is no sign-in: the service trusts `X-Metronome-Actor`. Bind to loopback for trusted
local clients, or make the service reachable only through an authenticating proxy. The proxy must strip
client-supplied actor headers and set the asserted actor from its verified identity. Never expose the
auth-off listener directly to an untrusted network.

## Ownership on claim

With `owner_on_claim: driver`, eligible drivers include the item's workstream owners and the instance
operators. An active collaborator of the item's workstream also qualifies on `plan start` or an unassigned
planning claim, but only with sign-in on and a verified identity on their own request. Neither the
assigned runner's sign-in nor recorded assignment evidence qualifies a collaborator under this rule. Only
owners and operators can grant ownership of an existing workstream at runtime. Instance configuration
controls the operator list and can seed owners, and creating a workstream makes its creator an owner of
that new workstream. An operator can already make themselves the item owner with `metronome owner`.
An actual transfer gives the driver item-owner powers, including plan approval and release sign-off
under the existing rules. The default `keep` does not transfer ownership.

With sign-in on, `plan start` and an unassigned planning claim require the caller's signed-in issuer and
subject to transfer ownership. For owners and operators, an assigned planning claim uses the assignment's
recorded issuer and subject instead (board sessions count). Handoff records its actor's evidence; take-back
restores the previous assignment, including any evidence it had. Historical assignments without this evidence
do not transfer in sign-in mode. With sign-in off, only owners and operators qualify for the transfer as
assigners or `plan start` callers. Trusted clients assert identities, and unassigned claims never transfer ownership.

Intake identities (including the instance actor), every workstream's `run_as` identity, `[bot]` actors, the
effective `review.trusted_bots` and `review.required_ai_reviewers`, and run tokens do not qualify. These are
extra filters to keep known services from collecting approval asks, not the gate. A run-token event marker
is not sign-in evidence for an assignment, even if the token's claimant is an owner or operator.

## Run tokens

A successful slice, planning or release claim returns `run_token` in the API response. It is an opaque bearer
of the form `mrt_<run-id>_<random-secret>`. Treat the entire value as a secret. The event log contains
only its hash at issuance and a short token ID on authenticated actions, not the bearer. Run-token
requests are attributed to the claimant, including their OIDC issuer and subject when available.

The token can report, ask, submit, propose, report a release outcome or drop on its own run, and read that
run, its history and its brief (`GET /v1/runs/{id}/brief`).
It cannot claim or assign work, start a plan, approve plans, sign off releases, change settings, use intake or act on another run,
even through the trusted in-process HTTP transport. An explicit run bearer is authenticated before local trust applies.
A valid token used outside its scope or with the wrong actor gets 403; an invalid, replaced, expired or closed-run
token gets 401 for reads and new commands. After closure or expiry, the same token and request ID
can still retrieve that token's previously recorded command result without changing state.
Renewing a lease extends the token's lifetime.
An active token survives a service restart. Retrying an open claim with its original request ID and
claimant identity issues a replacement and invalidates the previous token.

Run tokens work even with OIDC off, where they are optional and clients without them retain their
existing access. Run and dispatch pass the bearer to children over HTTPS or loopback configurations,
not the person's credentials. Wrappers also use the fresh claim token to propose plans or report releases
over those transports. See [runner credentials](runners.md#sign-in-and-child-credentials).
Never write a run token to `METRONOME_BRANCH_FILE`. The wrapper and server refuse submitted branches
containing a run-token or GitHub-token shape, whichever credential authenticates the submit.

## Permission matrix

The engine checks current roles before housekeeping, request-ID replay and writes. A refusal returns
403 with no events. A sign-in proves identity; it does not grant a workstream role. These checks apply
to API, CLI, MCP, Slack and board decisions. Open board admission grants read access, not contribution
or management authority. An unauthorized write returns a role-specific 403 without ending an open-mode session.

| Action in sign-in mode | Required authority |
| --- | --- |
| Read; own personal rules add/remove/share/unshare; copy any live shared rule; own Slack preference | Any verified person |
| Create a workstream | Any verified person under `workstream_creation: anyone`; operator under `operators` |
| Draft action proposals | Any verified bearer; plan approval addressee must currently qualify |
| Confirm/decline proposals | Addressed person, with current authority for the confirmed action |
| Answer ordinary asks (`answer`, `flags resolve`, MCP `answer_ask`) | Addressed person or active contributor on that workstream |
| Raise asks; start/propose/drop plans; assign/unassign; claim/run work; adopt PRs | Active collaborator, workstream owner or operator |
| Handoff/take-back | Contributor on each affected workstream, preserving creator/item ownership restrictions |
| Plan approve/send-back/decide, release sign-off | Item owner with an active workstream role; only plan approve/send-back permit a distinct named approver without a role |
| Collaborator item-owner plan approve/send-back | Allowed under existing plan-gate and self-approval rules; another collaborator cannot approve/refuse that item |
| Change item owner | Current item owner with a role, or operator; owner/operator may recover an unroled current owner; target needs a role |
| Manual release-done | Active item owner, distinct recorded item approver, or operator, preserving sign-off ownership checks |
| Failed-release `release fix`, `answer --choice fix-forward/release-done/drop`, MCP `fix_forward_release`, and Slack choices | Active item owner, distinct recorded item approver or operator; Slack also requires the delivered ask addressee. No run tokens or local-loop exception |
| Revise criteria / permanently drop slice | Active item owner; slice drop also permits workstream owner/operator |
| Limits, inherit, settings, repos, groups, sources, dispatchers, owners, collaborators, members, merge-hold release | Workstream owner/operator |
| Request collaborator access | Verified person with no role on that workstream; withdraw is requester-only |
| Approve/decline collaborator access | Workstream owner/operator other than the requester |
| Source adopt, archival and repository rename | Operator |
| Backlog sync, unnamed intake, publisher advance | Workstream owner/operator or trusted in-process loop |
| Named-source intake, source publisher writes | Trusted in-process loop only |
| GitHub reporting/poller writes, including PR approval/merge observations, review-approvals, approval-withdrawn, review-read, triage-ask, triage-ask-cleared and automated merge start/result/recovery | Operator or trusted in-process loop; adoption has the contributor exception |
| Auto-merge veto/clear | Active item owner, recorded item/slice approver with current contribution on the workstream, workstream owner or operator |
| MCP `merge_pr` | Exact merge-ask addressee, plus live GitHub merge gates; collaborator status alone grants nothing |
| HTTP tick / CLI tick | Operator; trusted local-loop context alone does not qualify |

Generic ask answers cannot replace plan approval, release sign-off, merge, review, reply or auto-merge
hold decisions. Hand-proposed plans now require the active item owner or distinct named approver,
preserving the separate-person rule. Contribution never grants arbitrary plan or PR approval.
A pending amend nomination grants plan-decision powers only; veto/clear and manual release use the
recorded item approver, never the pending amend approver. The same recorded-approver rule applies to
failed-release choices. An unroled failed-release ask owner can answer normally or choose `run-again`,
but cannot choose fix-forward, release-done or drop.

Run callbacks (heartbeat, flag, submit, release, release-report and propose) accept a run's own token
or trusted local loop for a dispatcher run. Other runs require current contribution eligibility; bearer
callbacks also require the claimant or workstream owner/operator, with propose restricted to the claimant.
Revocation or collision immediately refuses a collaborator's callbacks, including its run token; background
tick expires the unrenewed lease. Public loopback HTTP cannot create trusted local-loop context.

### Upgrade and rollout

Both file `workstreams[].members` and runtime-added `RuntimeMembers` lose driver eligibility and grant no
permissions. Move eligible people to collaborators; member records and `/members` CRUD remain replay-compatible.
`config check` warns on non-empty file members without failing. Collaborator collisions with current
service actors or any runtime `run_as` make the recorded role inactive immediately, including after restart.
An unseeded file collaborator colliding with replayed runtime `run_as` is seeded inactive so startup succeeds.

Remote standalone `github poll` now requires an operator; use supervised local loops for service actors.
Automated merge start, result recording and timed unknown-outcome recovery use the same operator/local-loop
gate, including retries. A run token cannot authorize them; refused starts do not read live approvals.
Signed-in `github adopt` records only the adoption, including when invoked by an operator, and exits
successfully without attempting operator-only checks or review reporting. Ensure a supervised GitHub
poller is running, or have an operator run `github poll` afterward. Auth-off and trusted local adoption
retain immediate follow-up polling.
Workstream owners can no longer run HTTP/CLI tick unless also operators. Generic `flags resolve` narrows
to addressed ordinary asks or workstream contributors. Hand-proposed plan approval narrows to the active
item owner or distinct named approver. Intake owners without a role under `owner_on_claim: keep` need an
owner/operator to reassign to an eligible owner. Review existing automation for the matrix before upgrading.

Failed-release automation using `release fix`, `POST /v1/items/{id}/release-fix`, `answer --choice`,
MCP `fix_forward_release` or Slack choices must meet the release-decision authority above. Item owners
without an active role and ordinary ask addressees lose these powers; authorized retries recheck current
roles before replay, with 403 and zero events after revocation. Plain answers and `run-again` remain ordinary
addressed answers. Local-loop context alone grants no release-decision authority.

Review triage reporting (`POST /v1/github/triage-ask` and `/v1/github/triage-ask-cleared`) follows the
operator/local-loop reporting gate, including retries after role revocation. Conversation-only triage
asks accept ordinary addressed or contributor answers; triage with unresolved threads requires a reply
or fix on GitHub, and MCP refuses direct answers before confirmation.
