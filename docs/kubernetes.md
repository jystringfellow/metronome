# Running Metronome on Kubernetes

The chart at `deploy/helm/metronome` runs one `metronome serve` process with its configured intake,
publish and GitHub polling loops. By default it uses Recreate: the old writer stops before the new
one starts. PostgreSQL is the recommended hosted store and the chart default, with opt-in standby
rollouts described below. SQLite on a persistent volume is also supported. Neither the database server nor an identity provider is
installed by the chart.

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
the board. Startup and liveness probes use `/healthz`; readiness uses `/readyz` to check store health after replay, or to admit bounded waiting traffic
in standby mode. Probes directly address Metronome, not an authenticating proxy.

## Two replicas with a permanent standby

Set `standby.enabled=true` and `standby.replicas=2` to run one writer and one permanent warm standby. The
default `standby.replicas: 1` renders the single replica of today. Values above 1 need `standby.enabled=true`
and PostgreSQL. Each pod passes `--advertise-url http://$POD_IP:7340` (the pod IP comes from the downward API),
so the Service can reach either pod: the standby is Ready (`/readyz` is `200 standby`) and forwards every
request to the writer, returning the writer's status and body. If the writer pod is evicted or its connection
drops, the standby takes the writer lock, holds requests for up to `standby.hold` meanwhile, and answers `503`
with `Retry-After: 1` if the hold expires. Only bodies with a `Content-Length` of at most 1 MiB, up to 32 at a
time, are buffered and replayed; larger, unsized or excess bodies are streamed once. A write the writer may have
received before it went away is replayed only if it carries `Idempotency-Key`; otherwise the client gets `502`
`bad_gateway` (the write may have been applied). See
[Permanent standby](operations.md#permanent-standby-and-finding-the-writer).

On an IPv6 pod `serve` brackets the bare address, so the writer publishes `http://[<pod-ip>]:7340`. By default pod IPs
must be private: `serve` refuses an advertise URL whose host is not a loopback, private (10/8, 172.16/12, 192.168/16,
IPv6 `fc00::/7`) or shared (`100.64.0.0/10`) address, because advertisements are not authenticated and the
standby forwards credentials to them. On clusters whose pod IPs are global unicast (public IPv4, or a global IPv6 pod
network), set `standby.advertiseAllowGlobal=true`: the chart then passes `--advertise-allow-global`, which accepts
global-unicast IP literals both in the pod's own advertise URL and in the writer address a standby reads. Link-local,
multicast and unspecified addresses stay refused. Only enable it where the pod network is not reachable by untrusted
peers, for example behind a NetworkPolicy. Anyone who can connect to the database and hold the writer lock can
publish a writer address, so the CIDR list is required: set `standby.advertiseAllowGlobalCIDRs` to the pod network's
CIDRs (for example `[2001:db8:1::/64]`) and the chart passes `--advertise-allow-global-cidr`. A global-unicast
address outside those CIDRs is refused in both places. Private, shared, loopback and in-cluster names are accepted
regardless of the list. The chart refuses to render `standby.advertiseAllowGlobal=true` with an empty list, and
`serve --advertise-allow-global` without `--advertise-allow-global-cidr` exits with a usage error. Without the list
the writer address is taken from the `application_name` of the lock holder's connection, and a crafted
`application_name` could name any public host: a standby would then forward client traffic and credentials to it.

With `standby.replicas` above 1 the chart renders a default `topologySpreadConstraints` entry (`maxSkew: 1` on
`kubernetes.io/hostname`, `whenUnsatisfiable: ScheduleAnyway`, selecting the release's pods), so the two replicas
land on different nodes when more than one is available and a single node loss cannot take out both. It is a
preference: on a one-node cluster both pods still schedule. Set the top-level `topologySpreadConstraints` to a list
to replace it (for example a zone spread), or to `[]` for none; `affinity` is applied independently.

A standby polls PostgreSQL with a 30 second deadline on each connect and on each cheap poll of the writer lock and
recorded schema version. A connection that a network fault silently black-holes is therefore dropped and reopened
within about 30 seconds plus the retry backoff (at most 10 seconds), rather than reporting `200 standby` until the
kernel gives up. The deadline does not bound the wait for the schema gate or the full compatibility check that runs
once per connection and after a schema change: a writer can hold the gate through a long migration, and the check
scans every event, so on a large database it can legitimately take longer. A standby that cannot reach the
database for 2 minutes exits. A standby that stops, drains or is fenced lets forwards it already sent to a healthy
writer finish instead of cancelling them. Each forward stays bounded by `standby.hold` and its 15 second attempt
timeout, and `serve` waits at most 5 seconds for in-flight requests after the drain delay before it closes them.

Because the standby forwards to the writer's pod IP, any NetworkPolicy that restricts port 7340 must still allow
ingress on port 7340 from the other Metronome pods, selected by the chart's pod labels
`app.kubernetes.io/name` and `app.kubernetes.io/instance`. For example, for release `metronome`:

```
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: metronome-pod-to-pod
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: metronome
      app.kubernetes.io/instance: metronome
  policyTypes: [Ingress]
  ingress:
    - from:
        - podSelector:
            matchLabels:
              app.kubernetes.io/name: metronome
              app.kubernetes.io/instance: metronome
      ports:
        - port: 7340
          protocol: TCP
```

NetworkPolicies are additive: keep the policies that admit the ingress or proxy path and kubelet probes
alongside this one.

With board sign-in (`config.auth.board_origin`) and `standby.replicas` above 1, the chart appends
`standby.podNetworks` to `config.auth.trusted_proxies` (after the explicit list, if any). The writer then sees
the standby pod as a trusted peer and honours the `X-Forwarded-For` hop the standby appends, so sign-in rate
limiting keys on the real client rather than on the standby pod. There is no default, because any pod in a
trusted network can supply `X-Forwarded-For` for rate-limit keying: set `standby.podNetworks` to the cluster's
pod CIDRs (for example `["10.244.0.0/16"]`), or to `[]` to trust none, in which case the writer keys rate limiting
on the standby pod. The chart refuses to render with `standby.replicas` above 1 and `board_origin` set until
`standby.podNetworks` is a list. One replica renders no change.

```
standby:
  enabled: true
  replicas: 2
  podDisruptionBudget:
    enabled: true   # minAvailable: 1; requires replicas of at least 2
```

`standby.podDisruptionBudget.enabled` adds a PodDisruptionBudget with `minAvailable: 1`, so a node drain never
evicts both pods. The chart refuses it with one replica, where it would block every drain.

Without `auth.board_durable_sessions`, board sessions live in the memory of the pod that signed the user in, so
a takeover signs board users out; with it on, the new writer honours them. To tell which pod is the writer, call `/readyz` on each pod: the writer answers
`{"status":"ready"}` and the standby answers `{"status":"standby","writer":"http://<pod-ip>:7340"}`.

## Standby rollouts (PostgreSQL only)

Standby is opt-in: with the default `standby.replicas: 1` the chart keeps one desired replica, with one
surge candidate and exactly one writer. With `standby.replicas: 2` it keeps two desired replicas (one writer,
one permanent standby) plus one surge candidate, so a rollout replaces the pods one at a time and the
verification below expects two replacement pods. It requires PostgreSQL through a direct or session-preserving connection; transaction
pooling cannot preserve writer and marker locks. SQLite is refused. `authProxy.enabled=true` is
also refused: the Service targets the proxy container, whose shutdown this protocol does not drain.

Enable in two steps. First pin a published handoff-capable image with standby still off, accepting
one Recreate interruption. The illustrative `1.4.2` above does not establish standby support. Save
the previous image digest and configuration for rollback. Clear a stale digest when switching tags
(a digest takes precedence). Set `terminationGracePeriodSeconds` to at least 20 in this first step
(30 below), even though standby is off. Kubernetes uses the terminating pod A's own grace period;
setting the floor only on candidate B in step 2 does not protect the first handoff.
On a two-replica install (`standby.replicas: 2` in `values.yaml`), also set `standby.replicas=1` in this
step, because the chart refuses `standby.replicas` above 1 with standby off; for the same reason set
`standby.podDisruptionBudget.enabled=false`, which the chart refuses with one replica. Both are harmless on a
single-replica install. The second step returns to the replica count and budget in `values.yaml`.
With your chosen compatible tag in `STANDBY_VERSION`, run:

```sh
helm upgrade metronome deploy/helm/metronome -f values.yaml \
  --set-string image.tag="$STANDBY_VERSION" --set-string image.digest= \
  --set standby.enabled=false,standby.replicas=1,standby.podDisruptionBudget.enabled=false,terminationGracePeriodSeconds=30
kubectl rollout status deployment/metronome
kubectl exec deployment/metronome -c metronome -- metronome --server http://127.0.0.1:7340 version
```

Confirm `/readyz` reports `ready` and a safe application read works before the second upgrade:

```sh
helm upgrade metronome deploy/helm/metronome -f values.yaml \
  --set-string image.tag="$STANDBY_VERSION" --set-string image.digest= \
  --set standby.enabled=true,terminationGracePeriodSeconds=30
kubectl rollout status deployment/metronome
```

Rollout success does not establish completed takeover: B may still report `standby` or
`taking_over` when Kubernetes removes A. A failure during replay, configuration apply or owner
seeding after A is removed is an outage, even after `kubectl rollout status` succeeds.
`maxUnavailable: 0` protects against candidate failures before B reports Kubernetes Ready; it
does not preserve A after B becomes available.

After the second upgrade, identify B explicitly. Once rollout completes, require exactly
`standby.replicas` non-terminating pods owned by the Deployment's current ReplicaSet, and select the
one that is the writer (adjust namespace/release names, and `REPLICAS`, as needed):

```sh
set -eu
REVISION=$(kubectl get deployment metronome -o jsonpath='{.metadata.annotations.deployment\.kubernetes\.io/revision}')
RS=$(kubectl get replicasets -l app.kubernetes.io/instance=metronome -o json | \
  jq -er --arg revision "$REVISION" '[.items[] | select(
    any(.metadata.ownerReferences[]?; .kind == "Deployment" and .name == "metronome") and
    .metadata.annotations["deployment.kubernetes.io/revision"] == $revision
  )] | if length == 1 then .[0].metadata.name else error("expected current ReplicaSet") end')
REPLICAS=1   # set to standby.replicas
PODS=$(kubectl get pods -l app.kubernetes.io/instance=metronome -o json | \
  jq -er --arg rs "$RS" --argjson replicas "$REPLICAS" '[.items[] | select(.metadata.deletionTimestamp == null and
    any(.metadata.ownerReferences[]?; .kind == "ReplicaSet" and .name == $rs)
  ) | .metadata.name] | if length == $replicas then .[] else error("expected \($replicas) replacement pods") end')
echo "$PODS"
B=$(echo "$PODS" | head -n 1)
test -n "$B" && kubectl port-forward "pod/$B" 7340:7340
```

Keep that port-forward in the foreground. In another terminal, run this bounded check against B,
requiring the JSON field `status` to equal `ready`, rather than only HTTP 200. With two replicas only
one pod becomes the writer: if B stays `standby`, the check times out; stop the port-forward and
run the check against the other pod in `PODS`, which must reach `ready`, and confirm B's `/readyz`
`writer` field names that pod's IP.

```sh
set -e
python3 - <<'PYTHON'
import json, time, urllib.error, urllib.request

deadline = time.monotonic() + 120
while time.monotonic() < deadline:
    try:
        with urllib.request.urlopen('http://127.0.0.1:7340/readyz', timeout=2) as response:
            state = json.load(response)['status']
        if state == 'ready':
            print('Replacement takeover completed')
            break
        if state not in ('starting', 'standby', 'taking_over'):
            raise SystemExit('Verification failed: unexpected readiness state ' + str(state))
    except urllib.error.HTTPError as error:
        raise SystemExit('Verification failed: readiness HTTP ' + str(error.code))
    time.sleep(1)
else:
    raise SystemExit('Verification failed: replacement never reached ready')
PYTHON
metronome --server http://127.0.0.1:7340 board --json
```

Use your normal CLI sign-in for the safe application read and inspect its result. A timeout,
unexpected state, failed read or startup failure means verification failed. Stop the port-forward
when finished. Repeat this final ready-state and application check after a compatible rollback.

This selects RollingUpdate with `maxSurge: 1`, `maxUnavailable: 0`, `minReadySeconds: 5`,
`--standby` and `--standby-hold 25s`. The candidate cold-replays only after acquiring ownership;
it does not preload an engine or run loops while waiting. Readiness is 503 while starting, 200
in compatible `standby` and `taking_over`, 200 `ready` after replay/configuration/owner seeding,
and 503 while draining or fenced. Application requests wait before authentication through standby
and takeover with one arrival-based deadline, not a new timeout per state. Hold expiry or startup
failure returns 503 with `Retry-After: 1`. Allow a client and ingress latency budget of at least
27s for the default 25s hold, and measure replay/configuration time at your log size.

Continuity is conditional: candidate B must be routable before old A's stale routes end, and A's
stale routing must end before its default 3s drain ends. Measure from the observation of B's 200
readiness: M is the interval until A receives SIGTERM, P is the delay until B is actually routable,
and S is the post-signal overlap until A's stale routes end. Require `P <= M + S` and `S < drain`.
Measure both route addition and removal through your actual data plane. `minReadySeconds` delays Deployment availability and old-pod removal; it does not
delay Service eligibility after readiness. B can receive requests immediately, so this availability
delay counts against each request's arrival-based `standby.hold`. Five seconds is not a universal
routing guarantee.

### Upgrades that change the schema

An upgrade whose image adds PostgreSQL schema steps rolls out with standby on like any other. The
candidate starts against the older schema, reports 200 `standby` and becomes Kubernetes Ready
without changing the schema, so the rollout progresses while the incumbent keeps serving. When the
incumbent drains and releases the writer lock, the candidate runs the pending steps once, inside its
takeover under the schema gate, then replays and reports `ready`; its log prints one `PostgreSQL schema
migrated` line per step. Take a backup before the upgrade. The candidate still refuses, and the rollout
stalls with the incumbent serving, a schema that is damaged or ahead of what it can read. Rolling back
after the takeover migrated works only to an image that meets the new version's minimum reader, which an
additive step keeps; otherwise the earlier image refuses to start and you restore the backup with all
writers stopped. See [Schema migrations](operations.md#schema-migrations).

### Verify routing in staging

Run these observations in separate foreground terminals while performing a compatible image
upgrade. Watch EndpointSlices for the release's Service (adjust namespace and Service name if
needed), recording timestamps, readiness and termination changes:

```sh
kubectl get endpointslices -l kubernetes.io/service-name=metronome \
  --watch --output-watch-events -o json | jq --unbuffered -c \
  '{observed_at: (now | todateiso8601), event: .type, endpoints: .object.endpoints}'
kubectl get pods -l app.kubernetes.io/instance=metronome --watch \
  --output-watch-events -o json | jq --unbuffered -c \
  '{observed_at: (now | todateiso8601), event: .type, pod: .object.metadata.name, terminating: .object.metadata.deletionTimestamp, conditions: .object.status.conditions}'
```

An EndpointSlice update alone does not prove ingress or data-plane convergence. Correlate pod
readiness/termination and endpoint changes with timestamped application requests through the real
Service or ingress. For example, run this bounded parallel read loop with `READ_URL` set to a safe
application read URL, such as the authenticated `/v1/board` route. Supply any required staging
authentication through a protected `STAGING_BEARER_TOKEN` environment variable when needed; do not
put tokens in the script. Each request uses a fresh connection, no retries or redirects, and reports
status, transport errors and latency:

```sh
export READ_URL=https://metronome.example.com/v1/board
python3 - <<'PYTHON'
import concurrent.futures, datetime, os, time, urllib.error, urllib.request

class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None

def read(_):
    started = time.monotonic()
    timestamp = datetime.datetime.now(datetime.timezone.utc).isoformat()
    headers = {'Connection': 'close'}
    if os.environ.get('STAGING_BEARER_TOKEN'):
        headers['Authorization'] = 'Bearer ' + os.environ['STAGING_BEARER_TOKEN']
    request = urllib.request.Request(os.environ['READ_URL'], headers=headers)
    try:
        with urllib.request.build_opener(NoRedirect).open(request, timeout=30) as response:
            response.read()
            result = str(response.status)
    except urllib.error.HTTPError as error:
        result = str(error.code)
    except Exception as error:
        result = 'transport: ' + str(error)
    print(timestamp, result, round(time.monotonic() - started, 3), flush=True)

def observe(worker):
    for _ in range(120):
        read(worker)
        time.sleep(0.25)

with concurrent.futures.ThreadPoolExecutor(max_workers=8) as pool:
    # Independent workers keep observing when one request is held.
    list(pool.map(observe, range(8)))
PYTHON
```

Also perform a controlled, uniquely identified staging write (for example, create a disposable item
with the CLI), retain its acknowledged ID, and read it back after takeover and after rollback.
Check application results as well as HTTP status. Record gaps, latency and which pod handled each
request using ingress/access logs. Raise `standby.minReadySeconds` and repeat if B becomes routable
too late, and raise `standby.hold` with it: for example, add
`--set standby.minReadySeconds=12,standby.hold=40s` to the upgrade and raise client/ingress budgets
to at least 42s (also raise the request loop's 30s timeout). The chart requires a Go duration string
of at least 1s, and refuses unless the hold strictly exceeds `minReadySeconds + 18` seconds:
3s drain plus the 15s release allowance. This is only a minimum configuration budget; allow extra
headroom for measured replay/configuration/owner seeding, controller delays and admitted writes.
The default 25s hold cannot cover a 12s availability delay plus that 18s allowance. A longer
availability delay cannot fix stale routes lasting beyond A's drain or replay exceeding the hold.

### Shutdown and rollback

With standby enabled, `terminationGracePeriodSeconds` must be an integer at least 20; the default
remains 30. The floor covers the default 3s drain plus the 15s graceful orchestration budget with
a small margin, not an absolute exit bound. An already admitted write can take its existing 30s
transaction bound plus cleanup; increase grace for that exception and measured workload needs.
At grace expiry Kubernetes can SIGKILL the pod. Session loss releases ownership and B cold-replays
durable events, but in-flight requests/responses can fail. This fallback is not seamless shutdown
evidence. Do not add a preStop sleep in place of the server's sequenced drain and release.

Rolling back to a standby-off chart revision uses Recreate and interrupts service. To turn standby off
with `helm upgrade` on a two-replica install, set `standby.enabled=false,standby.replicas=1,standby.podDisruptionBudget.enabled=false`
in the same step, as in the first enablement step: the chart refuses `standby.replicas` above 1 with standby
off, and the budget with one replica. An image-only
rollback below the standby-capable version while retaining standby flags exits on unknown flags
and crash-loops; with `maxUnavailable: 0`, the incumbent writer keeps serving while the rollout
stalls. A compatible standby rollback still requires schema/event compatibility and a persisted
read/write check. An incompatible schema rollback requires all writers stopped and a pre-upgrade
backup restored. Follow the [version rollback procedure](operations.md#postgresql). Same-binary
restart tests are not historical-image rollback evidence; rehearse the designated earlier image
in staging before release.

Pending device/redirect sign-in flows are always replica-local, so overlap can disrupt an in-progress
sign-in. Board sessions are replica-local unless `auth.board_durable_sessions` is on; with it on they live in
the store and the new writer honours them after takeover and keeps refreshing them with the identity provider until
`auth.board_session_max_lifetime` or the provider's SSO session ends them (see
[durable board sessions](authentication.md#durable-sessions)). Without it, overlap requires signing in again.
Keep these limits in staging and release evidence alongside routing and rollback checks.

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
| `standby.enabled`, `standby.hold`, `standby.minReadySeconds` | Opt-in PostgreSQL overlap (false), request hold (25s), and positive integer Deployment availability delay (5s). |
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
for the supported GitHub credential base names and `METRONOME_BOARD_SESSION_KEY`. `METRONOME_DB` is managed by `asFile`, not `secretFiles`.
Duplicate names, missing Secret names or keys, and generated paths that overlap a configured connector
token name are refused.

The chart refuses `secretEnv`, `envFromSecrets`, and `extraEnv` entries with a `secretKeyRef`, known
credentials, DB names, declared names or their generated `_FILE` names, configured connector tokens, or
names that look secret (`TOKEN`, `SECRET`, `PASSWORD`, `PASSWD`, `PRIVATE_KEY`, `API_KEY`, `CREDENTIAL`, or
`PAT` as a whole name or final `_PAT` suffix). The native GitHub App key and board session key paths can still be set when they
don't collide with a declared path. The chart does not inspect referenced Secrets or their contents,
environment injected outside the chart, or `authProxy` settings. Neither chart nor runtime can detect
every credential under a neutral, unconfigured name. File delivery keeps values out of the initial
container environment (including `tini` at PID 1); it does not prevent children from reading files they
can access or from reading credentials intentionally passed to them.
File mode cannot be used with `config.slack`, which still requires a direct `METRONOME_SLACK_BOT_TOKEN`.

### Board session key

[Durable board sessions](authentication.md#durable-sessions) (`config.auth.board_durable_sessions`) need a
32-byte key, encoded as standard base64 (for example the output of `openssl rand -base64 32`), held in an
existing Secret. Supply it in one of two ways; never put it in `config`, `values.yaml` or `extraEnv`.

- `secretFiles`: add `{name: METRONOME_BOARD_SESSION_KEY, secretName: <Secret>, key: <key>}`. The chart
  projects the key under `/run/metronome/secrets`, sets `METRONOME_BOARD_SESSION_KEY_FILE` to its path and
  passes `--secret-file METRONOME_BOARD_SESSION_KEY`. This is file mode, so the rules above apply, and the
  chart refuses a direct `METRONOME_BOARD_SESSION_KEY` in `extraEnv` there.
- A native file: mount the Secret yourself (for example with `extraVolumes` and `extraVolumeMounts`) and set
  `extraEnv: [{name: METRONOME_BOARD_SESSION_KEY_FILE, value: /path/to/key}]`. The chart accepts this
  whenever `secretFiles` doesn't also declare `METRONOME_BOARD_SESSION_KEY`, which would generate the same
  path, and the serve process reads the file at startup. The server accepts exactly one of the direct
  variable, the native file or the `--secret-file` form.

In both cases `serve` captures the key and scrubs `METRONOME_BOARD_SESSION_KEY` and
`METRONOME_BOARD_SESSION_KEY_FILE` from its environment, so neither reaches a child process.

To rotate the key, update the Secret and restart the pods (for example `kubectl rollout restart`); projected
Secret files are not re-read by a running process. Rows sealed with the old key stop opening, so every board
session ends and people sign in again. Rotate in one rollout. A replica that cannot open a row deletes it,
so while old and new pods overlap, sessions signed in on either side are removed by the other. Expect to
sign in again once the rollout finishes, then confirm the board loads with the new key and delete the old
Secret value.

With `standby.replicas: 2` and `database.type: postgres`, a rollout or takeover keeps durable board sessions:
they live encrypted in the database, and every replica opens them with the same key. Keep the key identical on
all replicas. Pending sign-in flows (a device code or redirect not yet completed) stay in the memory of the
replica that started them, so a flow in progress when that pod stops must be restarted. Sessions that finished
signing in are unaffected.

A durable session still ends when its sign-in token expires. Refresh tokens are not kept yet; sessions that
last as long as the SSO session, with refresh, arrive in a later part.

## Authenticating proxy and ingress

To use Metronome OIDC, put `auth` in the instance configuration. You may set
`ingress.allowWithoutProxy: true` when Metronome enforces authentication itself. Keep anonymous reads
off unless the data is intended to be public or the proxy and network policy protect those reads.
With a browser sign-in proxy, forward `Cookie`, `Origin`, `X-Metronome-Board` and `Authorization`
unchanged on `/v1/`, including `/v1/auth/config`. If necessary, bypass the proxy's browser sign-in
redirect for API calls. Metronome authenticates API requests itself; probes stay open. A proxy
session and proxy identity headers are not Metronome credentials.

To enable [board sign-in](authentication.md#board-sign-in), set `auth.board_origin` to the public
HTTPS origin, not the internal service address. Without `auth.board_durable_sessions`, board sessions
live in the memory of the pod that signed the user in, so a pod restart or a standby takeover signs board
users out and they must sign in again. With `auth.board_durable_sessions` on, sessions survive the restart
or takeover until the token expires. When `authProxy.enabled` and `config.auth.board_origin`
are set, the chart defaults `config.auth.trusted_proxies` to `["127.0.0.1/32", "::1/128"]` unless
you supply a list. An explicit `[]` opts out. Add ingress CIDRs only if those actual infrastructure
hops appear in the sanitized `X-Forwarded-For` chain and can be trusted to preserve it; see the
[proxy-chain contract](authentication.md#board-sign-in). Rate-limit `POST /v1/session/start` at the ingress.

Enable the setting on staging first. Use the real ingress to verify that two clients land in separate
sign-in buckets, and check device sign-in, a revision-pinned approval and its audit identity, and a CLI
bearer command. Rehearse rollback by removing `config.auth.board_origin`, `config.auth.board_sign_in_timeout`
and `config.auth.trusted_proxies` and redeploying: `/v1/session/*` must return `404` and the board and
CLI must load as before. Enable production only after staging and review gates pass.

For [redirect sign-in](authentication.md#redirect-sign-in), also set
`config.auth.board_client_id` (and optionally `config.auth.board_auto_sign_in`), and register
`<board_origin>/v1/session/callback` with the issuer. Route `GET /v1/session/callback` to Metronome
with `Cookie` and the query string unchanged, and without a proxy sign-in redirect or an injected
`Authorization` header, which the callback refuses. Pending redirect flows are per-replica
memory. With a forwarding standby (`standby.replicas: 2`), the standby forwards `/v1/session/start` and the
callback to the writer, so both reach the same process and no sticky routing is needed. The sessions a
completed redirect installs live in the store and transfer across replicas, restarts and takeovers until the
token expires when `auth.board_durable_sessions` is on; with it off they are per-replica memory too.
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
direct in-cluster access to the pod's port 7340; a proxy is not a network policy. With
`standby.replicas` above 1, such a NetworkPolicy must still allow ingress on port 7340 from the other
Metronome pods (selected by the chart's `app.kubernetes.io/name` and `app.kubernetes.io/instance` pod
labels), because the standby forwards every request to the writer's pod IP; see the pod-to-pod example in
[Two replicas with a permanent standby](#two-replicas-with-a-permanent-standby).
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
