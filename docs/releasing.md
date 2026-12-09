# Making a release

A release is a `vMAJOR.MINOR.PATCH` tag. `.github/workflows/release.yml` publishes the server image
`ghcr.io/jystringfellow/metronome` and, from the `cli` job, the CLI archives, a GitHub release and the
Homebrew and Scoop tap. The image and the CLI carry the same version, so `metronome version` can warn a user
whose CLI is a minor version or more away from the server.

## Cutting a release

1. Check that main passes CI and that the [one-time setup](#one-time-setup) is done.
2. Tag the chosen commit and push the tag: `git tag v1.4.2 <commit> && git push origin v1.4.2`.
3. Watch the release workflow. The `cli` job builds the archives, attests them, creates the GitHub release
   with generated notes, and commits the new formula and manifest to the tap.
4. Check the result by installing or upgrading the CLI as the [README install section](../README.md#install)
   describes, then running `metronome version`. It should print the tag and the tagged commit on its CLI line,
   and the tag for the server once the server runs the new image. When checking an install:
   - **Trust:** newer Homebrew refuses to load the formula until the third-party tap, or this one formula, has
     been trusted once. A fresh machine needs that step before the install works.
   - **Shadowing:** a copy installed earlier with `go install`, in `$GOPATH/bin` and often earlier on `PATH`,
     runs in place of the package-manager install. If the CLI line does not show the new tag, remove that copy
     or reorder `PATH`.
   - **Upgrades:** a machine that already has the CLI needs the README's upgrade command after each release;
     the tap update alone does not replace the installed binary.

A prerelease tag such as `v1.5.0-rc.1` creates a GitHub prerelease but leaves the tap unchanged.

## CLI release

The `cli` job runs `go run ./scripts/release` with these commands:

| Command | What it does |
| --- | --- |
| `build -version TAG -out dist` | Cross-compiles `./cmd/metronome` with `CGO_ENABLED=0` and `-trimpath` for darwin/amd64, darwin/arm64, linux/amd64, linux/arm64 and windows/amd64, stamped with the tag, commit and modified state. Writes `metronome_<version>_<os>_<arch>.tar.gz` (`.zip` on Windows) holding the binary, `LICENSE` and `README.md`, and `checksums.txt` in `sha256sum` format. |
| `verify -version TAG -dir dist` | Checks that every target's archive is present and listed, that nothing unlisted is present, and that every SHA-256 matches. |
| `formula` / `scoop -version TAG -dir dist` | Prints `Formula/metronome.rb` or `bucket/metronome.json` pointing at the release's download URLs and checksums. |
| `github-release -version TAG -dir dist` | Runs `gh release create TAG --verify-tag --generate-notes` with the archives and `checksums.txt`. |
| `publish -version TAG -dir dist -tap OWNER/homebrew-public` | Clones the tap, writes both files, and commits and pushes them to its default branch. Skips prereleases and does nothing when the files already match. |

Every command that reads `dist` verifies it first, so a missing, extra or mismatched checksum stops the
release before anything is published. Build provenance comes from `actions/attest-build-provenance`, which
attests every archive named in `checksums.txt`; users check it with
`gh attestation verify FILE --repo playlist-tech/metronome`.

The tests in `scripts/release` run under `go test ./...` in CI. They generate a formula and a manifest from a
sample release and compare them with `scripts/release/testdata/`, refuse missing and mismatched checksums,
build archives from a stub program, and publish to a local bare repository. After changing the templates,
regenerate the golden files with `go test ./scripts/release -update`.

## One-time setup

- **Tap repository:** `playlist-tech/homebrew-public`, which holds `Formula/metronome.rb` for Homebrew and
  `bucket/metronome.json` for Scoop. The [README install section](../README.md#install) has the commands
  users run.
- **Releaser GitHub App:** install the organization's releaser App on `homebrew-public` only, with
  **Contents: read and write**. Store its App ID as the repository secret `RELEASER_APP_ID` and its private
  key (PEM) as `RELEASER_APP_PRIVATE_KEY` in this repository. The workflow mints an installation token with
  `actions/create-github-app-token`, limited by `repositories: homebrew-public` and
  `permission-contents: write`. The token is masked in logs, is revoked when the job ends, and reaches git
  only through `GIT_CONFIG_*` environment variables, never a command line or output. No personal token is
  used.
- **Workflow:** `.github/workflows/release.yml` carries the `cli` job, one image tag line and the image build
  stamps, shown below as the change from the previous workflow. Agent runners often cannot push workflow
  files; when a branch arrives without it, a maintainer applies this snippet by hand.

### Workflow snippet

```diff
@@ -77,6 +77,8 @@ jobs:
       - uses: actions/checkout@v4
         with:
           persist-credentials: false
+      - id: stamps
+        run: sh .github/release/stamps.sh >> "$GITHUB_OUTPUT"
       - uses: docker/setup-qemu-action@v3
       - uses: docker/setup-buildx-action@v3
       - id: meta
@@ -88,6 +90,7 @@ jobs:
           flavor: latest=auto
           tags: |
             type=semver,pattern={{version}}
+            type=semver,pattern={{version}},prefix=v
             type=semver,pattern={{major}}.{{minor}}
             type=semver,pattern={{major}},enable=${{ !startsWith(github.ref, 'refs/tags/v0.') }}
             type=edge,branch=main
@@ -106,6 +109,10 @@ jobs:
           tags: ${{ steps.meta.outputs.tags }}
           labels: ${{ steps.meta.outputs.labels }}
           annotations: ${{ steps.meta.outputs.annotations }}
+          build-args: |
+            VERSION=${{ steps.stamps.outputs.version }}
+            COMMIT=${{ steps.stamps.outputs.commit }}
+            MODIFIED=${{ steps.stamps.outputs.modified }}
           sbom: true
           provenance: mode=max
           cache-from: |
@@ -117,3 +124,38 @@ jobs:
         env:
           DIGEST: ${{ steps.build.outputs.digest }}
         run: cosign sign --yes --recursive "${IMAGE}@${DIGEST}"
+
+  cli:
+    if: startsWith(github.ref, 'refs/tags/v')
+    needs: test
+    runs-on: ubuntu-latest
+    permissions:
+      contents: write
+      id-token: write
+      attestations: write
+    steps:
+      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
+        with:
+          persist-credentials: false
+      - uses: actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5 # v7.1.0
+        with:
+          go-version-file: go.mod
+          cache: false
+      - run: go run ./scripts/release build -version "$GITHUB_REF_NAME" -out dist
+      - uses: actions/attest-build-provenance@4d101475d8b20a2381f78447822ac1eab6504dd8 # v4.2.2
+        with:
+          subject-checksums: dist/checksums.txt
+      - run: go run ./scripts/release github-release -version "$GITHUB_REF_NAME" -repo "$GITHUB_REPOSITORY" -dir dist
+        env:
+          GH_TOKEN: ${{ github.token }}
+      - id: tap-token
+        uses: actions/create-github-app-token@f418cff399f7aef4c2f0ad47e25ca7a6abbdd6fc # v3.4.0
+        with:
+          app-id: ${{ secrets.RELEASER_APP_ID }}
+          private-key: ${{ secrets.RELEASER_APP_PRIVATE_KEY }}
+          owner: ${{ github.repository_owner }}
+          repositories: homebrew-public
+          permission-contents: write
+      - run: go run ./scripts/release publish -version "$GITHUB_REF_NAME" -repo "$GITHUB_REPOSITORY" -dir dist -tap "$GITHUB_REPOSITORY_OWNER/homebrew-public"
+        env:
+          TAP_TOKEN: ${{ steps.tap-token.outputs.token }}
```

The added `type=semver,pattern={{version}},prefix=v` line also tags the image `v1.4.2` for tag `v1.4.2`, so
the image and the CLI share the release tag. The `cli` job needs `contents: write` to create the release and
`id-token: write` and `attestations: write` for provenance; the image job's permissions are unchanged.

The image job runs `.github/release/stamps.sh` and passes its `version`, `commit` and `modified` outputs to
the Dockerfile's `VERSION`, `COMMIT` and `MODIFIED` build args. A server built from tag `v1.4.2` reports
`"version": "v1.4.2"` from `/healthz`, the same string the CLI from that tag carries, so `metronome version`
warns on stderr when the CLI and server differ in major or minor version. Main builds report `devel` with
their commit, and the warning ignores `devel`.

## Server image

After the main branch passes CI, a maintainer tags its chosen commit `vMAJOR.MINOR.PATCH`
(or `vMAJOR.MINOR.PATCH-rc.N` for a prerelease) and pushes that tag. The workflow checks formatting,
runs vet and race tests, smoke-tests the container, and builds linux/amd64 and linux/arm64 images.
It publishes a multi-platform index with BuildKit SBOM and provenance attestations and signs
the published digest with keyless Cosign using the GitHub Actions OIDC identity. Main builds are
published separately; pull requests test the image without publishing or signing.

The image job stamps builds with `stamps.sh` but does not run the probes yet. Images published before the
stamping workflow show `version: "devel"`, `commit: ""` and `modified: null` from `/healthz`.
A follow-up will add probes of both architectures before merge and after publication.
The planned post-push check gates signing, not publication: a failed probe leaves the tags published and does not sign.

The helpers in `.github/release/` compute and check stamps:

| Trigger | Version stamp |
| --- | --- |
| Tag | Exact tag, including `v`, prerelease and build metadata |
| Push to main | `devel` |
| Pull request | `devel` |

`stamps.sh` also reports the checked-out HEAD commit and whether tracked or untracked changes exist.
Clean release builds are expected. `platform-digest.sh linux/amd64` (or `linux/arm64`) reads an OCI index
from stdin or a file argument and resolves a unique child digest, excluding attestation manifests.
`verify-published.sh` takes `IMAGE`, `DIGEST`, `VERSION` and `COMMIT` from the environment, resolves both
children of the published index, and calls `probe-healthz.sh --pull --platform <platform> --version <version>
--commit <commit> <image>@<child-digest>` for each. The probe checks the image architecture and HTTP 200
`/healthz` response for the exact stamps and boolean `modified: false`.
The probe checks will be wired into `release.yml` in a follow-up.

Run `sh .github/release/test.sh` locally, or run `TestReleaseScripts` through Go tests. Both require
`sh`, `git` and `jq`; the stub tests need neither Docker nor network access.

| Trigger | Image tags |
| --- | --- |
| `v1.4.2` | `1.4.2`, `v1.4.2`, `1.4`, `1`, `latest` |
| `v0.3.0` | `0.3.0`, `v0.3.0`, `0.3`, `latest` |
| `v1.5.0-rc.1` | `1.5.0-rc.1`, `v1.5.0-rc.1` |
| Push to main | `edge`, `main-<short sha>` |
| Pull request | None published |

Only stable releases update `latest`. Publish stable tags in release order, since a later workflow
run can move the rolling tags. Pin an exact version or digest rather than a rolling tag for repeatable
deployments. See [container usage](container.md) for signature and SBOM verification.

After the first successful push, a maintainer must check that the registry package is linked to the
public repository, allows that repository's Actions workflow to publish, and is set to **public**.
Verify that the image can be pulled without signing in. The workflow uses the repository's
`GITHUB_TOKEN` for publication, not a long-lived personal token.

Update `GO_VERSION` in the Dockerfile when the major/minor Go version in `go.mod` changes. Review
`ALPINE_VERSION` and `GH_VERSION` for supported updates and rebuild both architectures. The gh
download is pinned by release version and verified against that release's checksum list before
extraction.
