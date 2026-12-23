# Release signatures

Release workflows publish SHA256SUMS with the SHA-256 digest of each release asset. The owner signs its exact bytes offline and uploads SHA256SUMS.sig, a base64-encoded Ed25519 signature. CI holds no signing key.

The updater can verify the signature and match the asset against the signed digest before replacing a binary. The daily and spare public keys are configured. A missing signature warns while an invalid signature or a mismatch stops the update. During this warning stage, an attacker can delete the signature and force digest-only verification. A future release can require signatures.

The shell and PowerShell installers do not verify these signatures. The Docker image's update scripts do not verify them either.

## After a release

Sign the release, then run `bash scripts/post-tag-check.sh <owner/repo> <tag>`. It fails when the published release has no SHA256SUMS or no SHA256SUMS.sig. It does not verify the signature.

`urnet-tools` has the same file name in every release. The updater therefore also
requires a signed list to name `urnetwork-provider-<tag>.tar.gz` of the version it
is installing, so a signed list from another release is refused.
