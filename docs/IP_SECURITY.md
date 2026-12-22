# IP security: mail submission

TCP port 25 is local only. The SMTP guard requires a TLS ClientHello on ports 465 and 2465. Ports 587, 2525, 2587 and 3535 permit bounded EHLO/STARTTLS negotiation before a TLS ClientHello. On a provider, these ports share a fixed limit of 60 new connections per authenticated remote client in any rolling hour; client-side guards do not impose this limit. Retransmitted SYNs and refused connections do not count again. The provider retains at most 1,024 clients and refuses a new client when full until records expire. This line has no memory-ledger charge for the fixed table. A refusal is logged as `smtp connection limit`. The limit is intended for personal mail rather than bulk sending.

The guard retains up to 1,024 active flow markers. One client holds at most 128 of them, refused connections included, so it cannot take the table from the others; at its share its own oldest flows make room. A FIN keeps its marker for a short bounded linger so retransmitted encrypted data can still pass; a reset removes it. When the table is full, a new connection takes the place of a refused connection's marker. If there is none, and the new flow cannot be retained without evicting another client's flow, the provider silently drops that flow's packets until capacity is available.

# IP security: CFAA reputation feed exemptions

`CfaaReputationExemptAddrs` (`ip_security_cfaa_exempt.go`) and `security/main.go` subtract well-known exempt endpoints (such as published resolvers and Telegram endpoints) from generated reputation feeds so those endpoints are not blocked by CFAA feeds.

# IP security: peer-to-peer candidates

The policy judges tunneled packets. A peer-to-peer connection is another way a peer can make this host send packets: its ICE candidates name the addresses this host sends connectivity checks to. So a peer's candidates are checked before use (`transport_p2p_webrtc_candidate.go`), both trickled ones and the candidate lines of its offer or answer. The address must be public unicast and not this host or on one of its links, and a hostname candidate is dropped. A same-network peer (`ProvideMode_Network`, the user's own device) may offer any address, its LAN included, so a user's devices still connect directly.
