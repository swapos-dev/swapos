# Releases

A release is built, signed and published by `.github/workflows/release.yml`.
No release has been made yet.

## Assets

`<v>` is the tag, for example `v1.2.3`.

| Asset | Content |
| --- | --- |
| `swapos-<v>-linux-amd64.tar.gz` | static `swaposd` and `swapos`, `LICENSE` |
| `swapos-<v>-linux-arm64.tar.gz` | the same for arm64 |
| `swapos-<v>-alpine-amd64.qcow2` | Alpine VM image, compressed qcow2 (bootable as is) |
| `swapos-<v>-alpine-amd64.raw.xz` | the same image as a raw disk, xz-compressed |
| `SHA256SUMS` | SHA-256 of the four files above |
| `SHA256SUMS.sigstore.json` | Sigstore bundle with the signature of `SHA256SUMS` |

Only the amd64 image is boot-tested (`image/smoke/smoke.sh`). The arm64 binaries
are cross-compiled and not run in the workflow.

## Verify a download

You need [cosign](https://docs.sigstore.dev/cosign/system_config/installation/)
v3 or later. Download the assets you want, `SHA256SUMS` and
`SHA256SUMS.sigstore.json` into one directory. Set `TAG` to the release you meant
to download, then check the signature first and the files second:

```sh
TAG=v1.2.3
cosign verify-blob SHA256SUMS \
  --bundle SHA256SUMS.sigstore.json \
  --certificate-identity "https://github.com/swapos-dev/swapos/.github/workflows/release.yml@refs/tags/${TAG}" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com &&
  sha256sum --check --ignore-missing SHA256SUMS
```

The identity says the signature was made by this repository's release workflow,
running on that tag. Do not replace it with a loose pattern. `--ignore-missing`
skips assets you did not download; every file you did download must be reported
as `OK`.

## Cut a release

1. The repository must be public. Signing writes a permanent entry, including the
   repository and workflow names, to the public Rekor transparency log. While the
   repository is private the `publish` job is skipped.
2. All action refs in the workflow must be pinned (see below).
3. Run the `release` workflow by hand (`workflow_dispatch`) on the commit you want
   to release. It builds and boot-tests everything without signing or publishing.
4. Create and push an annotated tag `vX.Y.Z`, or `vX.Y.Z-rc.1` for a pre-release.
   Other forms, including build metadata (`+...`), fail the build.
5. Check the release page and run the verification above on the published files.

Only a pushed `v*` tag signs and publishes. Pull requests (that change the
workflow or `scripts/release.sh`) and manual runs stop after the checksums and
upload nothing.

If `publish` fails, look at the release page before re-running the job:
`gh release create` fails if a release for the tag already exists, so delete an
incomplete one first. A re-run signs again, which adds another log entry. The
assets are handed between the jobs as a workflow artifact kept for one day; after
that, re-run the whole workflow.

Anyone who can push a `v*` tag can publish a signed release. Restrict that with a
tag ruleset in the repository settings.

## Action pins

Every action in `release.yml` is pinned by full commit SHA, with the version in a
comment. To find a SHA when you update one:

```sh
git ls-remote https://github.com/actions/checkout 'refs/tags/v4*'
```

For an annotated tag use the line ending in `^{}`: that is the commit. Write it as
`uses: actions/checkout@<40 hex characters> # vX.Y.Z`.
