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
metronome --server https://metronome.example.com board
metronome logout --server https://metronome.example.com
```

An optional actor domain strips a matching `@domain` suffix (case-insensitive), refusing other domains.
The signed-in actor replaces the `$USER` fallback. An explicit `--as` or `METRONOME_ACTOR` must match.
The event feed records the verified issuer and subject alongside the actor for authenticated writes.

Metronome checks the signature (RS256 or ES256), issuer, audience and expiry, allowing 60 seconds of
clock skew. It refreshes signing keys after an hour and rate-limits refreshes on an unknown key to one
per 30 seconds. A missing or invalid token gets 401, an actor mismatch gets 403, and unavailable signing
keys get 503. Probes and static board assets stay open. `anonymous_reads` also makes board, events and
workstream reads public to anyone who can reach the API, including audit subjects in the events feed.
A supplied bearer must still be valid. Leave anonymous reads disabled unless that data should be
visible or an authenticating proxy and network controls restrict all access to those routes.

The CLI stores tokens per server in `metronome/credentials` under the user's configuration directory,
with mode 0600. It refreshes them near expiry; if refresh fails, run `login` again. `logout` deletes the
local cache but does not revoke tokens at the provider. For CI, supply a bearer in `METRONOME_TOKEN`
instead; it takes precedence over the cache. Use HTTPS (HTTP is only accepted on loopback).

Behind an ingress that already signs users in, let bearer requests through to Metronome unchanged, or
exclude the relevant API paths from the proxy's browser redirect. Allow `/v1/auth/config` through for
device sign-in. Metronome validates bearers itself and does not trust proxy identity headers or cookies.
The browser board has no built-in sign-in flow; a proxy must forward a compatible bearer on its data
requests, or protect anonymous board reads itself. See [Kubernetes](kubernetes.md#authenticating-proxy-and-ingress).

The runner wrapper keeps its authentication, but child commands do not inherit the person's bearer
or use the cache by default. See [runner credentials](runners.md#sign-in-and-child-credentials).
