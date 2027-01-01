# Platform post-quantum server check

PQ-on clients can also check that a connection to the platform's own servers
ends at a holder of a server key the platform's pinned roots certified, beside
the normal WebPKI check. The check is added, not substituted: an attacker must
break both.

## Roots

`platform_auth_roots.go` pins two ML-DSA-87 public keys: the root, key id
`313c24b959a8c20ba9fd2f5dcaaa2958d747c79e034fb02cc1e8decc86f61ea7`, and its
spare, key id `6f9206e7c5fdd9b5d79f7cf418288c163e3173f507680c22e54665022f831ef3`.
They come from the owner's key ceremony of 2026-12-10; the private keys stay
in the vault. A spare needs no app release.

The root certifies short-lived ML-DSA-87 server keys by purpose (server,
key history, extender directory). A server key signs the connection's TLS
exporter (label `urnetwork-platform-auth-v1`, 32 bytes), so a relayed or
intercepted connection has another exporter and its proof fails. A certificate
lives at most seven days, and its dates are checked with ten minutes of clock
skew.

## Where the proof rides

`platform_auth.go` and `platform_auth_transport.go` ask on connections to the
hosts a policy names, only while the client is PQ-on (`SetPostQuantum(true)`):

- api over HTTP/1.1 and HTTP/2: the request header `X-UR-Platform-Auth` on
  api requests; the proof in `X-UR-Platform-Auth-Proof` on the first answer of
  each connection that asked.
- connect over WebSocket and H1+: the same header on the upgrade, and on the
  101 response.
- connect over QUIC (h3 and DNS-carried QUIC): a unidirectional stream the
  client opens beside its auth stream, and a unidirectional stream the server
  opens with the proof.
- Outcomes are counted in `PlatformAuthStats` and reported on a later proof
  request in `X-UR-Platform-Auth-Report`. The protocol format and golden
  vectors are in `protocol/platform_auth.go`.

The exporter is read from `crypto/tls` or the Chrome uTLS connection
(`chromeTlsConn.ExportKeyingMaterial`, with the TLS 1.3 config's renegotiation
cleared so uTLS exposes it), and from the QUIC connection's TLS state.

## Log mode, refusal gate

`PlatformAuthRefuseFromRelease` is `""`: no release refuses. A failed check is
counted (and reported) and the connection proceeds. Refusal is built into the
same code and held by the release string: a release at or after it checks a
new TCP connection with `GET /platform-auth` before any credential and returns
an `ErrPlatformAuthRefused` on a failure; a QUIC connection waits for the
proof before its auth. There is no remote switch.

The check proves who the server is. It does not require or look at the key
exchange group, so it gives no post-quantum confidentiality: a connection with
a classical key exchange can be `verified`.

When refusing turns on while a client runs (`platform_auth` set to `on`), each
dialer replaces its pooled API client, and each platform transport closes a
session that did not pass the check and dials it again. A dial or request
already in flight at that moment finishes as it started. A redirect from a
checked host to an unchecked one is refused.

## Status in this tree

- The connection check is present. The G6/G8 key-history and extender-directory
  signature checks (`platform_signature.go`) and the PQ-only key exchange
  policy (`net_key_exchange.go`) are not in this tree; the pinned protocol
  root purposes and format remain compatible.
- `ConnectSettings.PlatformAuthPolicy` is nil by default and a nil policy
  checks nothing. The sdk installs one for its stored spaces and sets its PQ
  state from the space's post-quantum setting.
- The provider installs one process default at start
  (`SetDefaultPlatformAuthPolicy`, `provider/platform_auth.go`), so the direct
  slot, every proxy slot and its own api requests carry it. `platform_auth`
  sets its mode: `default` is `PlatformAuthModeLog`, which never refuses even
  after `PlatformAuthRefuseFromRelease` is set, `on` is
  `PlatformAuthModeEnforce`, and `off` makes the policy PQ-off.
- The provider checks the hosts of its api and connect urls, and their `-v4`
  and `-v6` forms, that are under `bringyour.com` or `ur.network`.
- `urnet-tools proxy doctor` and `sn status` refuse under `on`. They read the
  stored or queued setting, or `URNETWORK_PLATFORM_AUTH` from their own
  environment. They do not see a value set only in the provider service's
  environment, and in `default` they check nothing.
- A claim daemon reads the setting at start and needs a restart to follow it.
- Not covered: DoH, `http://` and `ws://` urls (no TLS), and, outside `on`, the
  provider's few plain http clients (wallet, operator and token check
  requests).
- The weak-connection fix keys followed api connections by a weak pointer so a
  closed connection is not retained, and clears a pushed-out order slot.
