# Release signatures

Release workflows publish SHA256SUMS with the SHA-256 digest of each release asset. The owner signs its exact bytes offline and uploads SHA256SUMS.sig, a base64-encoded Ed25519 signature. CI holds no signing key.

The updater can verify the signature and match the asset against the signed digest before replacing a binary. Public keys are currently empty, so signatures are not checked and existing digest checks remain in use. Once keys are configured, a missing signature warns while an invalid signature or a mismatch stops the update. During this warning stage, an attacker can delete the signature and force digest-only verification. A future release can require signatures.

The shell and PowerShell installers do not verify these signatures.
