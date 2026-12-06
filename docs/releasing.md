# Making a release

The public image is `ghcr.io/jystringfellow/metronome`, published by
`.github/workflows/release.yml`.

After the main branch passes CI, a maintainer tags its chosen commit `vMAJOR.MINOR.PATCH`
(or `vMAJOR.MINOR.PATCH-rc.N` for a prerelease) and pushes that tag. The workflow checks formatting,
runs vet and race tests, smoke-tests the container, and builds linux/amd64 and linux/arm64 images.
It publishes a multi-platform index with BuildKit SBOM and provenance attestations and signs
the published digest with keyless Cosign using the GitHub Actions OIDC identity. Main builds are
published separately; pull requests test the image without publishing or signing.

The release workflow does not yet pass build stamps or run the probes. Until the first publication by a stamping workflow,
published builds that support `/healthz` build reporting show `commit: ""` and `modified: null`.
A follow-up will stamp builds and add probes of both architectures before merge and after publication.
The planned post-push check gates signing, not publication: a failed probe leaves the tags published and does not sign.

The helpers in `.github/release/` compute and check stamps ahead of workflow wiring:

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
These checks will be wired into `release.yml` in a follow-up.

Run `sh .github/release/test.sh` locally, or run `TestReleaseScripts` through Go tests. Both require
`sh`, `git` and `jq`; the stub tests need neither Docker nor network access.

| Trigger | Image tags |
| --- | --- |
| `v1.4.2` | `1.4.2`, `1.4`, `1`, `latest` |
| `v0.3.0` | `0.3.0`, `0.3`, `latest` |
| `v1.5.0-rc.1` | `1.5.0-rc.1` |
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
