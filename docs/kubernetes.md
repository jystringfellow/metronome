# Running Metronome on Kubernetes

The chart at `deploy/helm/metronome` runs one `metronome serve` process with its configured intake,
publish and GitHub polling loops. It uses a Recreate deployment strategy: the old writer must stop
before a new one starts. PostgreSQL is the recommended hosted store and the chart default; SQLite
on a persistent volume is also supported. Neither the database server nor an identity provider is
installed by the chart.

The chart still uses Recreate in this slice. PostgreSQL supports opt-in standby handoff for a
separately configured overlapping rollout: start the candidate with `--standby` behind a writer
with positive `--drain-delay`. Route only after 200 readiness (`standby`, `taking_over` or `ready`),
and remove a draining replica promptly. With probe measurement interval M, routing propagation P
and overlap S, require `P <= M + S` and `S < drain` (default drain 3s). The default request hold is
25s and the client latency budget is 27s. Allow termination grace greater than drain plus the 15s
graceful shutdown budget. That budget closes queued-write admission; a previously admitted
transaction may finish within its existing 30s bound, followed by bounded lock release/session
close. Size termination grace for that exception too. The session must be preserved by the
database connection path; transaction pooling cannot preserve the writer or marker locks.
Use only compatible, handoff-capable binaries for overlap and rollback; otherwise use Recreate. Retain the previous
image digest/config and follow the [version rollback procedure](operations.md#postgresql), including
a persisted read/write check. Browser sessions and pending device flows do not move with the
writer; overlap can require another board sign-in. Standby readiness permits bounded held requests
through config/owner seeding; it does not imply a warm replayed engine or active loops.

Use a published image version or digest. The examples use `1.4.2` as an illustrative version;
replace it with a published version supporting the options you enable. By default the Service is private (ClusterIP), ingress is disabled,
and no service account token is mounted. Enable [OIDC authentication](authentication.md) for a shared API.

## PostgreSQL (default)

Provision a PostgreSQL database and an existing Secret in the release namespace. Prefer your usual
secret store/controller. For a manual installation, put the PostgreSQL URL in a protected local file
`db-url` (without a trailing newline) and the GitHub token in `github-token`, and create the Secrets:

```sh
kubectl create secret generic metronome-db --from-file=url=./db-url
kubectl create secret generic metronome-github --from-file=token=./github-token
```

Keep credentials out of shell history, Git and Helm values; remove the local files securely when no
longer needed. Restrict Secret access with Kubernetes RBAC and use encryption at rest.

Save the following as `values.yaml`:

```yaml
image:
  tag: "1.4.2"
database:
  postgres:
    existingSecret: metronome-db
    asFile: true
config:
  version: 1
  workstreams:
    - name: example
      intake:
        every: 10m
        command: [metronome, github, issues, --repo, acme/app, --owner, pat]
secretFiles:
  - name: GH_TOKEN
    secretName: metronome-github
    key: token
```

```sh
helm install metronome deploy/helm/metronome -f values.yaml
```

The URL is selected by `--db-env METRONOME_DB`; with `asFile: true`, `serve` reads it via
`METRONOME_DB_FILE`, projected from the existing Secret's `url` key by default.

To sign in to GitHub as a GitHub App instead of with `GH_TOKEN`, see [running on Kubernetes](github-app.md#running-on-kubernetes)
in the GitHub App guide.

No database PVC is created. Use a different database or schema for each release; an advisory lock
enforces a single writer. Use the provider's backup and restore facilities. To migrate an existing
SQLite event log, stop its writer and follow the `migrate-store` procedure in [operations](operations.md).

## SQLite

Alternatively, save these values as `values.yaml`:

```yaml
image:
  tag: "1.4.2"
database:
  type: sqlite
  sqlite:
    persistence:
      size: 1Gi
config:
  version: 1
```

```sh
helm install metronome deploy/helm/metronome -f values.yaml
```

The database lives at `/data/metronome.db`. Use block-backed ReadWriteOnce storage with local filesystem
semantics (not NFS or SMB). Set `database.sqlite.persistence.storageClassName` to choose a storage class,
or leave it empty to use the cluster default. A chart-created PVC is retained on uninstall; to reuse
it, set `database.sqlite.persistence.existingClaim` to its name (normally `metronome-data`). Do not
delete the PVC unless you intend to delete the event log.

Create an online backup and copy it off the volume:

```sh
backup="metronome-$(date -u +%Y%m%dT%H%M%SZ).db"
kubectl exec deploy/metronome -c metronome -- mkdir -p /data/backups
kubectl exec deploy/metronome -c metronome -- metronome backup --db /data/metronome.db --to "/data/backups/$backup"
kubectl cp -c metronome "metronome-data-placeholder:/data/backups/$backup" "./$backup"
```

Replace `metronome-data-placeholder` with the running pod name (find it using
`kubectl get pods -l app.kubernetes.io/instance=metronome`). Keep the backup on a filesystem that
supports hard links until the backup command completes. To restore, scale the Deployment to zero,
wait for the pod to terminate, mount the PVC in a maintenance pod, and follow the SQLite restore
procedure in [operations](operations.md). Remove the maintenance pod before starting the writer again.

## Check the instance

```sh
kubectl rollout status deployment/metronome
kubectl port-forward svc/metronome 7340:7340
```

From another terminal, request `http://localhost:7340/readyz` and open `http://localhost:7340/` for
the board. Startup and liveness probes use `/healthz`; readiness uses `/readyz` to wait for replay
and check store health. Probes directly address Metronome, not an authenticating proxy.

## Configuration and values

Place the [instance configuration](configuration.md) under `config` as a YAML mapping (JSON is also
valid YAML). The chart writes it as JSON to a read-only ConfigMap mount and restarts the pod on a
configuration change. The service validates the JSON. Supply credentials through existing Secrets;
never put them in the configuration or literal environment values. Restart the pod after rotating
credentials: `serve` reads declared files only at startup, even if Kubernetes updates the projection.

`serve` removes captured startup credentials from its own process environment before listening. This
does not scrub `tini`'s environment in the container: a same-UID process may still read `/proc/1/environ`.
Account for that limitation or use Secret volume mounts where supported, such as for a GitHub App key.
See [startup secret handling](operations.md#startup-secret-handling) for the 64 KiB handoff limit and startup errors.

| Values | Purpose |
| --- | --- |
| `image.repository`, `image.tag`, `image.digest`, `image.pullPolicy`, `imagePullSecrets` | Image reference and pull settings; digest wins over tag. A tag or digest is required. |
| `database.type`, `database.postgres.existingSecret`, `database.postgres.key`, `database.postgres.asFile` | Store choice and existing PostgreSQL Secret reference; opt into projecting the DSN as a file with `asFile`. |
| `database.sqlite.persistence` | PVC size, storage class, access modes, annotations or existing claim. |
| `actor`, `config` | Default actor (`METRONOME_ACTOR`) and versioned instance configuration. |
| `branding.existingConfigMap`, `branding.files` | Existing ConfigMap and file keys for the board's branding assets. |
| `secretFiles` | Project existing Secret keys as files; each entry has `name`, `secretName` and `key`. |
| `secretEnv`, `envFromSecrets`, `extraEnv` | Legacy individual and whole-Secret environment references, and non-secret environment entries. |
| `resources`, `probes` | Container resources and startup, liveness, readiness settings. |
| `service`, `ingress`, `authProxy` | Service port/type, ingress hosts/TLS/class, and optional proxy sidecar. |
| `serviceAccount`, `podSecurityContext`, `securityContext` | Service account and security settings. |
| `nameOverride`, `fullnameOverride`, `podLabels`, `podAnnotations` | Naming and metadata. |
| `nodeSelector`, `tolerations`, `affinity`, `terminationGracePeriodSeconds` | Scheduling and termination settings. |
| `extraVolumes`, `extraVolumeMounts` | Additional mounts for operator-supplied tools. |

The pod runs as UID/GID 65532 with a read-only root filesystem, writable temporary directories at
`/tmp` and `/home/metronome`, and, with SQLite, the writable `/data` mount. PostgreSQL has no `/data`
volume. If custom tools need more writable storage, supply additional mounts. Use a derived image
as described in [container](container.md), set `image.repository` to its registry (for example
`registry.example.com/acme/metronome`), and pin its version or digest. The chart passes arguments to
the existing image entrypoint.

### Secret file mode and upgrades

Before enabling file mode, upgrade to an image supporting `serve --secret-files-only` and `--secret-file`.
Pin a supporting `image.tag` or `image.digest`; replace or clear any stale `image.digest`, which overrides
the tag. An older binary exits nonzero on the unknown flag before serving.

Move Metronome's entries from `secretEnv` and `envFromSecrets` to explicit `secretFiles` mappings. With
PostgreSQL, set `database.postgres.asFile: true` even when the only projected credential is the DSN. The
chart refuses `secretFiles` with PostgreSQL unless `asFile` is true, and refuses `asFile` with SQLite.
Without either opt-in, legacy environment delivery is unchanged.

File mode projects existing Secrets read-only under `/run/metronome/secrets` with mode `0440`, sets
`NAME_FILE` paths, and enables the serve guard. Names are uppercase identifiers (letters, digits and
underscores, not starting with a digit); reserved process names and `_FILE` suffixes are refused except
for the supported GitHub credential base names. `METRONOME_DB` is managed by `asFile`, not `secretFiles`.
Duplicate names, missing Secret names or keys, and generated paths that overlap a configured connector
token name are refused.

The chart refuses `secretEnv`, `envFromSecrets`, and `extraEnv` entries with a `secretKeyRef`, known
credentials, DB names, declared names or their generated `_FILE` names, configured connector tokens, or
names that look secret (`TOKEN`, `SECRET`, `PASSWORD`, `PASSWD`, `PRIVATE_KEY`, `API_KEY`, `CREDENTIAL`, or
`PAT` as a whole name or final `_PAT` suffix). The native GitHub App key path can still be set when it
doesn't collide with a declared path. The chart does not inspect referenced Secrets or their contents,
environment injected outside the chart, or `authProxy` settings. Neither chart nor runtime can detect
every credential under a neutral, unconfigured name. File delivery keeps values out of the initial
container environment (including `tini` at PID 1); it does not prevent children from reading files they
can access or from reading credentials intentionally passed to them.
File mode cannot be used with `config.slack`, which still requires a direct `METRONOME_SLACK_BOT_TOKEN`.

## Authenticating proxy and ingress

To use Metronome OIDC, put `auth` in the instance configuration. You may set
`ingress.allowWithoutProxy: true` when Metronome enforces authentication itself. Keep anonymous reads
off unless the data is intended to be public or the proxy and network policy protect those reads.
With a browser sign-in proxy, forward `Cookie`, `Origin`, `X-Metronome-Board` and `Authorization`
unchanged on `/v1/`, including `/v1/auth/config`. If necessary, bypass the proxy's browser sign-in
redirect for API calls. Metronome authenticates API requests itself; probes stay open. A proxy
session and proxy identity headers are not Metronome credentials.

To enable [board sign-in](authentication.md#board-sign-in), set `auth.board_origin` to the public
HTTPS origin, not the internal service address. The chart runs one replica: a pod restart drops
board sessions, so users must sign in again. When `authProxy.enabled` and `config.auth.board_origin`
are set, the chart defaults `config.auth.trusted_proxies` to `["127.0.0.1/32", "::1/128"]` unless
you supply a list. An explicit `[]` opts out. Add ingress CIDRs only if those actual infrastructure
hops appear in the sanitized `X-Forwarded-For` chain and can be trusted to preserve it; see the
[proxy-chain contract](authentication.md#board-sign-in). Rate-limit `POST /v1/session/start` at the ingress.

Enable the setting on staging first. Use the real ingress to verify that two clients land in separate
sign-in buckets, and check device sign-in, a revision-pinned approval and its audit identity, and a CLI
bearer command. Rehearse rollback by removing `config.auth.board_origin`, `config.auth.board_sign_in_timeout`
and `config.auth.trusted_proxies` and redeploying: `/v1/session/*` must return `404` and the board and
CLI must load as before. Enable production only after staging and review gates pass.

For [redirect sign-in](authentication.md#redirect-sign-in-backend-only), also set
`config.auth.board_client_id` (and optionally `config.auth.board_auto_sign_in`), and register
`<board_origin>/v1/session/callback` with the issuer. Route `GET /v1/session/callback` to Metronome
with `Cookie` and the query string unchanged, and without a proxy sign-in redirect or an injected
`Authorization` header, which the callback refuses. Pending redirect flows and sessions are per-replica
memory, so keep the chart's single replica or use sticky routing for `/v1/session/start` and the callback.
The callback's 20-per-minute limit is keyed like the start caps, so the same `X-Forwarded-For` and
`config.auth.trusted_proxies` setup applies. Rehearse rollback by removing `config.auth.board_auto_sign_in`
and `config.auth.board_client_id` with `config.auth.client_id` present and checking that device sign-in
returns a user code.
For auth-off deployments, follow the [trusted actor header requirements](authentication.md#workstream-management).

The optional sidecar is proxy-neutral. Supply a pinned proxy image that accepts the configured arguments
and can run with the pod's restricted security settings. It must listen on all pod interfaces and send
authenticated requests to `http://127.0.0.1:7340`. The Service forwards only to the proxy port when enabled.
For example, merge the following into your store and image values (adjust the illustrative proxy version,
identity provider settings and allowed users to your deployment):

```yaml
authProxy:
  enabled: true
  image:
    repository: quay.io/oauth2-proxy/oauth2-proxy
    tag: "v7.8.1"
  args:
    - --http-address=0.0.0.0:4180
    - --upstream=http://127.0.0.1:7340
    - --provider=oidc
    - --oidc-issuer-url=https://identity.example.com
    - --email-domain=example.com
    - --redirect-url=https://metronome.example.com/oauth2/callback
    - --reverse-proxy=true
  secretEnv:
    - name: OAUTH2_PROXY_CLIENT_ID
      secretName: metronome-proxy
      key: client-id
    - name: OAUTH2_PROXY_CLIENT_SECRET
      secretName: metronome-proxy
      key: client-secret
    - name: OAUTH2_PROXY_COOKIE_SECRET
      secretName: metronome-proxy
      key: cookie-secret
ingress:
  enabled: true
  hosts:
    - host: metronome.example.com
      paths:
        - path: /
          pathType: Prefix
  tls:
    - hosts: [metronome.example.com]
      secretName: metronome-tls
```

Provision the proxy credentials and TLS Secret separately. All board and API requests through the
Service must authenticate; the proxy does not provide per-action authorization. If an external
authenticating ingress controller protects the whole application instead, explicitly set
`ingress.allowWithoutProxy: true`. The chart otherwise refuses ingress without a proxy. Do not use a
public LoadBalancer or NodePort Service without authentication. Apply network controls to restrict
direct in-cluster access to the pod's port 7340; a proxy is not a network policy.
For private diagnostics with the proxy enabled, forward the Deployment's port 7340 locally rather
than the Service port. Only trusted operators should have permission to do this.

### Service mesh ingress and sidecar

With local-bind or redirect interception, an inbound mesh sidecar can open the connection to
Metronome from a local address. If the peer check below confirms those addresses, set
`config.auth.trusted_proxies` to `["127.0.0.6/32"]` for IPv4-only or `["127.0.0.6/32", "::6/128"]`
for dual-stack. Which addresses appear depends on the cluster's IP families and the mesh's interception
mode; `::6/128` is harmless when IPv6 is unused. Transparent interception (TPROXY) can preserve the
upstream source address, and a sidecarless or ambient path has no pod-local sidecar doing this handoff.
Verify the cluster's mesh configuration rather than reusing these loopback values for those paths.

The chart injects `["127.0.0.1/32", "::1/128"]` only when `authProxy.enabled` and
`config.auth.board_origin` are set and `config.auth.trusted_proxies` is absent. An explicit list is
preserved whether `authProxy` is on or off and replaces, rather than extends, the default, so list
only actual, trusted peers and hops on the path Metronome sees.

For this topology, verify that the ingress gateway appends its downstream peer to `X-Forwarded-For`
and that the inbound sidecar passes the header through without appending. Strip or overwrite
client-supplied forwarding headers at the outer HTTP trust boundary (the gateway, or a fronting
layer-7 load balancer) and preserve the sanitized hop order thereafter. If the app-facing peer
matches `auth.trusted_proxies`, Metronome walks `X-Forwarded-For` from right to left, skipping
trusted CIDRs and selecting the first untrusted IP. It does not consult the gateway's hop count.

For example, a layer-7 balancer supplies the sanitized client IP `198.51.100.10`. The gateway
appends its balancer peer `192.0.2.25`, and Metronome sees `198.51.100.10, 192.0.2.25` from
`127.0.0.6`. Trust both `127.0.0.6/32` and `192.0.2.25/32`: the walk skips the balancer and
keys on `198.51.100.10`. Without the balancer CIDR the key is `192.0.2.25`; adding that CIDR is
safe only if the balancer supplies a trustworthy client hop. Set any gateway trusted-hop count
to match the actual trusted upstream chain. Add other trusted proxy CIDRs only if they appear as
peers or header hops; the gateway's own IP does not appear in this example.

Another meshed pod that reaches the board through the same trusted sidecar peer can forge
`X-Forwarded-For`, spread starts across client buckets and exhaust the 64-pending-flow replica cap.
Forwarded headers never affect identity, authorization or origin checks. Require strict mTLS and a
mesh authorization policy admitting only the ingress gateway's authenticated workload identity
across the board's entire inbound path, with no bypass. Use network controls to restrict direct
unmeshed access to port `7340`, while preserving kubelet `/healthz` and `/readyz` probes without
exempting board or API traffic.

For the operator staging check described above, verify the mesh path and then run the two-client test:

1. For both known client IPs, verify the actual peer and sanitized `X-Forwarded-For` reaching
   Metronome on port `7340`. Inspect the sidecar's app-facing upstream source and header passthrough
   configuration or observe the app-facing traffic directly; the inbound listener's bind address is
   not enough. Apply the CIDR walk to confirm the peer is trusted, every trusted header hop is skipped,
   and each key is the known client IP, not an intermediary that could also yield separate buckets.
2. Use two distinct client IPs through the real ingress (and layer-7 balancer if present), routing
   both to the same clean replica. Send `POST /v1/session/start` with the configured `Origin`,
   `X-Metronome-Board: 1` and no `Authorization` header. Keep client A's first four successful
   starts pending without letting them expire. Confirm A's fifth returns Metronome's `429` JSON error
   with `code: rate_limited`, not an ingress-generated `429`, and that client B's first start succeeds.

## Branding

Create a ConfigMap in the release namespace using the files from the [theming example](theming.md):

```sh
kubectl create configmap acme-brand --from-file=brand/logo.svg \
  --from-file=brand/logo-dark.svg --from-file=brand/icon.png --from-file=brand/theme.css
```

Merge these values into your store and image values:

```yaml
branding:
  existingConfigMap: acme-brand
  files:
    logo: logo.svg
    logoDark: logo-dark.svg
    favicon: icon.png
    theme: theme.css
config:
  branding:
    name: Acme Delivery
    show_metronome_mark: true
```

The chart mounts the ConfigMap read-only at `/etc/metronome-brand` and sets the instance paths for
the configured keys. Use `data` for SVG and CSS and `binaryData` for PNG and WebP when writing the
ConfigMap as YAML. Don't also set file paths under `config.branding` when using this mount.
Changing only the contents of the existing ConfigMap requires restarting the pod (for example,
by bumping a value in `podAnnotations`); Metronome reads the files only at startup.
