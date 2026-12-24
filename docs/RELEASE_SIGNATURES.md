# Release signatures

Release workflows publish SHA256SUMS with the SHA-256 digest of each release asset. The owner signs its exact bytes offline and uploads SHA256SUMS.sig, a base64-encoded Ed25519 signature. CI holds no signing key.

The updater can verify the signature and match the asset against the signed digest before replacing a binary. The daily and spare public keys are configured. A missing signature warns while an invalid signature or a mismatch stops the update. During this warning stage, an attacker can delete the signature and force digest-only verification. A future release can require signatures.

`urnet-tools` prints `release signature verified` when it checked one. It asks for each signature file up to three times after a network error or a server error. A mirror used with `--url` must answer 404 for a file it does not have; any other answer, 403 included, stops the update.

An update that takes its version from the release feed never goes back to an older release: a provider or tool that is newer than the latest release is left as it is. To go back, name the version with `--tag`. An exact asset given with `--url` is installed as given. Versions that cannot be ordered, such as `dev`, are updated as before.

`urnet-tools` has the same file name in every release. The updater therefore also requires a signed list to name `urnetwork-provider-<tag>.tar.gz` of the version it is installing, so a signed list from another release is refused. An update pinned with `--url` and no `--tag` is the exception: the list only has to hold the digest of the downloaded tool.

The shell and PowerShell installers do not verify these signatures. The Docker image's update scripts do not verify them either.

## After a release

Sign the release, then run `bash scripts/post-tag-check.sh <owner/repo> <tag>` from a checkout with Go. It verifies the signature with the public keys built into `urnet-tools`, and compares SHA256SUMS with the asset digests of the published release. It fails on a missing or bad signature, on an asset that differs from the list, and on a `urnetwork-provider-`, `urnet-tools-` or `urnet-docker-` asset the list does not name.

## Rerunning the release workflow

A rerun builds new archives, so the old signature would no longer match. The workflow stops before the publish step when the release already has SHA256SUMS.sig. To rebuild, delete SHA256SUMS.sig from the release, rerun, and sign again.
