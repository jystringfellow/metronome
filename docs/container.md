# Running Metronome in a container

The generic Alpine-based image contains `metronome`, `gh`, CA certificates and `tini`. It supports
linux/amd64 and linux/arm64, runs as UID and GID 65532, and defaults to
`serve --addr 0.0.0.0:7340 --db /data/metronome.db`. Other commands replace that default command.

Once the [release workflow](releasing.md) is installed and the package is public, pull the image from
`ghcr.io/jystringfellow/metronome`. Pin a published version (or its digest) in production. Minor tags
track patch releases; `edge` follows main. The examples use `1.4.2` as an illustrative release tag;
replace it with a published tag.

For Kubernetes installations, see the [Helm chart guide](kubernetes.md).

## Persistent data

```sh
IMAGE=ghcr.io/jystringfellow/metronome:1.4.2
docker volume create metronome-data
docker run -d --name metronome -p 127.0.0.1:7340:7340 \
  -v metronome-data:/data "$IMAGE"
```

The board and API are not authenticated. Publish only to loopback or put an authenticating proxy
in front of both; do not expose the API directly to an untrusted network.

Run one server per database. SQLite uses WAL, so mount the whole `/data` directory on a local
filesystem, not NFS or SMB. A named volume starts with the image's directory ownership. For a
bind mount, create a dedicated directory and grant UID/GID 65532 write access:

```sh
mkdir -p metronome-data
sudo chown 65532:65532 metronome-data
docker run -d --name metronome -p 127.0.0.1:7340:7340 \
  -v "$PWD/metronome-data:/data" "$IMAGE"
```

Use one of these examples, not both. Stop and remove the container before replacing it, keeping the
volume. For a filesystem backup, stop the server before copying the database directory, including
any `-wal` and `-shm` files; do not copy a live database's files independently.

For hosted instances, PostgreSQL is recommended. Mount a protected file containing the URL from your
secret store (with no trailing newline, readable by UID/GID 65532). Override the default command;
no `/data` volume is needed for the PostgreSQL event store:

```sh
docker run -d --name metronome -p 127.0.0.1:7340:7340 \
  --mount "type=bind,source=$PWD/db-url,target=/run/secrets/db-url,readonly" \
  -e METRONOME_DB_FILE=/run/secrets/db-url \
  "$IMAGE" serve --addr 0.0.0.0:7340 --db-env METRONOME_DB \
  --secret-files-only --secret-file METRONOME_DB
```

Keep one server per database/schema and use a stop-then-start rollout. See [operations](operations.md)
for PostgreSQL setup, migration and backups. The image still defaults to SQLite for small installations.

`serve` removes captured DB and connector credentials from its own initial environment before serving;
it cannot remove values from the container's `tini` PID 1. A same-UID reader may still find injected
environment secrets in `/proc/1/environ`. Account for that when allowing same-UID commands, or mount
secrets as files where supported (for example the GitHub App key). See [startup secret handling](operations.md#startup-secret-handling)
for the handoff limit, failure messages and other exclusions. Standalone loop containers do not perform
the `serve` handoff.

Use a supporting image tag or digest before adopting these flags (for Helm, `image.digest` overrides
`image.tag`). An older image exits nonzero on the unknown flag before serving. You can use the same
pattern with SQLite and `GH_TOKEN_FILE` plus `--secret-file GH_TOKEN` for a configured GitHub loop.
File delivery keeps values out of `tini`'s initial PID 1 environment; the guard refuses known direct
credentials, not every value under a neutral name. It does not prevent another process from reading
mounted files its UID can access or protect intentionally inherited credentials. Restart to rotate.
These flags are for `serve`, not the standalone client commands below.

## Run the loops alongside the server

For a fresh setup (or after stopping and removing the previous server container), use a private
Docker network. Keep the volume from the named-volume example, and provide `GH_TOKEN` from your
secret store to the GitHub clients. Do not bake credentials into images. Client commands explicitly
set `--as` or `METRONOME_ACTOR` because `$USER` may be unset.

```sh
docker network create metronome
docker run -d --name metronome --network metronome -p 127.0.0.1:7340:7340 \
  -v metronome-data:/data "$IMAGE"
docker run --rm --network metronome -e METRONOME_URL=http://metronome:7340 \
  "$IMAGE" --as pat workstream create example
docker run -d --name metronome-poll --network metronome -e GH_TOKEN \
  -e METRONOME_URL=http://metronome:7340 "$IMAGE" --as github github poll --every 1m
docker run -d --name metronome-intake --network metronome -e GH_TOKEN \
  -e METRONOME_URL=http://metronome:7340 -e METRONOME_ACTOR=intake "$IMAGE" \
  intake --workstream example --every 10m -- metronome github issues \
  --repo acme/app --project acme/3 --instance hosted --owner pat
docker run -d --name metronome-publish --network metronome -e GH_TOKEN \
  -e METRONOME_URL=http://metronome:7340 -e METRONOME_ACTOR=publish "$IMAGE" \
  publish --workstream example --name board --every 1m -- metronome github publish \
  --project acme/3 --instance hosted
```

Wait for the server to start before creating the workstream or running the loops. Skip workstream
creation if it already exists. Give each token the permissions its command needs; see
[intake and publishing](intake.md) and [the poller](runners.md). Only the server accesses the
database. The hosted shadow deployment does not yet accept writes from laptops.

To use a [GitHub App](github-app.md) instead of `GH_TOKEN`, supply the App ID and private key to each
Metronome container running GitHub commands. For example, with the secret store injecting the key contents:

```sh
docker run -d --name metronome-poll --network metronome \
  -e METRONOME_GITHUB_APP_ID=123 \
  -e METRONOME_GITHUB_APP_PRIVATE_KEY -e METRONOME_URL=http://metronome:7340 \
  "$IMAGE" --as github github poll --every 1m
```

For a supervised instance supply these settings to `serve` instead. Optionally set
`METRONOME_GITHUB_APP_INSTALLATION_ID` to limit calls to one installation. Use `--assignee pat` for an App publisher.

## Extend the image

Organisations can add other intake tools (for example, the Azure CLI for `metronome ado items`)
in their own Dockerfile and registry. Here is an example adding `jq` for a custom source command:

```dockerfile
FROM ghcr.io/jystringfellow/metronome:1.4.2
USER root
RUN apk add --no-cache jq
USER 65532:65532
```

```sh
docker build -t registry.example.com/acme/metronome:1.4.2 .
```

Keep the inherited entrypoint and default command, and return to the non-root user after installing
tools. Keep organisation-specific scripts, configuration and credentials outside the public repository.

## Verify a release

This Cosign identity matches tag releases, not images published by pushes to main.

```sh
cosign verify \
  --certificate-identity-regexp '^https://github.com/jystringfellow/metronome/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com "$IMAGE"
docker buildx imagetools inspect "$IMAGE" --format '{{ json .SBOM }}'
```

## Build locally

From the repository root, with Docker and Buildx installed:

```sh
docker build -t metronome .
docker buildx build --platform linux/amd64,linux/arm64 .
```

The latter needs a builder supporting both target platforms (for example with emulation).

To stamp the build from the current checkout, pass its version, commit and working tree state:

```sh
version=$(git describe --tags --always) && commit=$(git rev-parse HEAD) &&
status=$(git status --porcelain) &&
docker build --build-arg VERSION="$version" --build-arg COMMIT="$commit" \
  --build-arg MODIFIED="$(test -z "$status" && echo false || echo true)" \
  -t metronome .
```

The build context excludes `.git`. Default local builds without build args report `version: "devel"`,
`commit: ""`, and `modified: null`. Older published images built with build reporting but before the
release workflow began stamping also have no verifiable commit or modified state.

To exercise the native image export and the two-platform OCI export with SBOM and provenance,
run `METRONOME_TEST_IMAGE_BUILD=1 go test -count=1 -timeout=30m -run '^TestContainerBuild$' ./cmd/metronome`.
This needs registry access and an OCI-capable builder. Both archives are temporary; neither is pushed.
