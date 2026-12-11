# H3 Auto

The `h3` control key selects which proxy slots may use H3, H3 over DNS and the DNS pump as fallbacks behind H1. Choose `auto` to grow and shed the set with memory pressure, `N` for up to N ranked proxies, or `all` to fill the memory-based ceiling.

```bash
urnet-tools set h3 auto    # grow and shed the proxy fallback set
urnet-tools set h3 10      # select up to ten ranked proxies
urnet-tools set h3 max     # use the full memory-based capacity
urnet-tools set h3 direct  # direct identity only
urnet-tools set h3 off     # H1 only
```

The setting is live and persists across restarts. Clearing it restores `URNETWORK_H3` and the startup default. With a proxy list, the default is `direct` unless `URNETWORK_H3` enables H3 beside H1 on the direct identity. Moving between `direct`, `N`, `all` and `auto` keeps the same policy on the direct identity.

## Proxy requirements

A selected proxy can start the fallback carriers after the UDP check returns `ok`. The check verifies that its SOCKS5 UDP relay works and that the TCP and UDP exit addresses match. A verdict such as `unknown`, `no-relay` or `mismatch` keeps the proxy's H3 fallbacks parked. If an active slot loses its `ok` verdict, its live H3 endpoints close.

QUIC datagrams travel through the SOCKS5 UDP relay. The provider resolves each carrier name with DNS over HTTPS (DoH) through a SOCKS CONNECT stream on the same proxy. It reaches DoH servers at preset IP addresses and uses TLS certificate verification. IP-literal carriers skip DNS. The host may look up the proxy itself when it is configured by hostname. Use an IP-literal proxy address to avoid this bootstrap lookup.

## Memory ceiling

All three proxy modes use the effective memory limit, including a cgroup limit where set. The ceiling allows one proxy slot per 64 MiB. Limits below 2 GiB give zero proxy slots. The hard ceiling is 64 slots.

| Effective memory limit | Proxy slot ceiling |
| :--- | ---: |
| Below 2 GiB | 0 |
| 2 GiB | 32 |
| 3.1 GiB | 49 |
| 4 GiB and higher | 64 |

The transport budget also admits each H3 transport. Its base reservation has a 3 MiB floor when a memory target is set. DNS packet translation adds 144 KiB. The primary proxy transport uses H3. An optional IPv6-pinned companion uses H1 only. Racing two candidates can require a temporary extra claim. This is budgeted working memory. Actual RSS depends on the transport and traffic. A transport creates its bounded DoH cache on the first name lookup and closes it on teardown.

## Auto pressure tiers

When you enter `auto`, the target starts at zero. Every 30 seconds it uses the worst of memory pressure stall information, memory availability against the effective limit, and heap use against the soft memory limit. The smoothed pressure rises quickly and decays slowly.

| Smoothed memory pressure | Next target |
| :--- | :--- |
| At least 0.75 | 0 |
| 0.50 to below 0.75 | Smaller of the previous target, 16 and capacity |
| 0.30 to below 0.50 | Smaller of the previous target and capacity |
| Below 0.30 | Add up to 4 proxies within the ceiling |

Below 0.30, reaching 64 can take about eight minutes. The hold band prevents one calmer sample from restoring a shed slot. The pressure monitor runs with self-heal disabled too. Fixed settings `all` and `N` use the same memory ceiling and transport admission. The pressure tiers apply to `auto`.

## Ranking and changes

Members that remain eligible keep their places. Vacancies go to graded proxies first, then by grade score, decayed earnings and proxy key. A proxy that joins the set may need a relaunch to add the fallbacks. Relaunches are spaced by 300 ms, and a proxy serving clients is retried once a minute for up to an hour. Shedding a proxy closes its H3 endpoints immediately. Its H1 session can continue while it waits for a relaunch.

## Monitoring

The mode application log reports the number of proxy slots selected and the number ready for H3 with a verified UDP relay. A pressure-driven target change logs when the ranked set changes.

```text
[h3] auto: 16 -> 20 proxies get the fallback transports (memory pressure 0.12, capacity 64)
```

Check `urnet_h3_*`, `urnet_transport_frames_total{mode,dir}`, `[proxy][udp]` verdicts and `[h3]` refusal lines. `urnet_h3_proxy_refusals_total{reason}` exposes the fixed reasons `not_ok`, `no_factory` and `resolver_failed`. The refusal log is limited to one line per slot per minute.

See [Configuration](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Configuration#-control-socket--runtime-settings), [Monitoring](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Monitoring) and the [log reference](https://github.com/full-bars/urnetwork-3.23-fix/blob/main/LOG_REFERENCE.md#widening-or-narrowing-the-h3-key-relaunches-proxies).
