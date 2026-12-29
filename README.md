<div align="center">

# ⛓ UrNetwork 3.23-fix

**A URnetwork provider for people who run many proxies.**<br>
Install it with one command, manage it with one tool, and see what every proxy is doing.

[![Release](https://img.shields.io/github/v/release/full-bars/urnetwork-3.23-fix?labelColor=171717&color=FF570A)](https://github.com/full-bars/urnetwork-3.23-fix/releases)
[![CI](https://github.com/full-bars/urnetwork-3.23-fix/actions/workflows/build.yml/badge.svg)](https://github.com/full-bars/urnetwork-3.23-fix/actions)
![Go Version](https://img.shields.io/github/go-mod/go-version/full-bars/urnetwork-3.23-fix?labelColor=171717&color=FF570A)
![Activity](https://img.shields.io/github/commit-activity/m/full-bars/urnetwork-3.23-fix?labelColor=171717&color=FF570A)
[![CodeRabbit Pull Request Reviews](https://img.shields.io/coderabbit/prs/github/full-bars/urnetwork-3.23-fix?utm_source=oss&utm_medium=github&utm_campaign=full-bars%2Furnetwork-3.23-fix&labelColor=171717&color=FF570A&link=https%3A%2F%2Fcoderabbit.ai&label=CodeRabbit+Reviews)](https://coderabbit.ai)

[**Get started**](#-get-started) · [**Daily commands**](#-daily-commands) · [**Find an answer**](#-find-an-answer) · [**Docker**](#-docker) · [**Bittensor SN25**](#-get-paid-on-bittensor-subnet-25) · [**All docs**](#-all-documentation)

<img src="docs/images/urtop-overview.png" width="860" alt="The Overview page of urnet-tools top: billable and total traffic graphs, one dot per proxy colored by health, client count, memory and recent events. The figures are example data.">

<sub><code>urnet-tools top</code>, the live dashboard. Example data.</sub>

</div>

## ✨ What you get

| | |
| :--- | :--- |
| 🩺 **Proxy health you can see**<br>Every proxy gets an A to F reachability grade, and the provider checks it again on a schedule. | 🔄 **Changes without a restart**<br>Add or remove proxies while the provider runs. New ones load within seconds. |
| 🚀 **Updates with a safety net**<br>On systemd hosts, [HotSwap](https://github.com/full-bars/urnetwork-3.23-fix/wiki/HotSwap) starts the new version before the old one stops, and rolls back if the new one fails. | 🎛 **Tuning that fits the machine**<br>Profiles from a small VPS to a large server. `auto` picks one from your RAM. |
| 📊 **Real numbers**<br>A live terminal dashboard, billable and total traffic history, and [Prometheus metrics](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Monitoring) with a Grafana dashboard. | 🌍 **Help for censored networks**<br>The optional [extender role](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Extender) lets people in censored countries reach URnetwork through your host. |

What changed against the original provider, feature by feature: [FORK_CHANGES.md](FORK_CHANGES.md).

## 🚀 Get started

You need an **auth code** from the [web app](https://ur.io/app) or the URnetwork mobile app. The provider only dials out, so it works behind a home router or on a mobile (CGNAT) connection with no open ports.

### 1. Install

Pick your system:

<details>
<summary>🐧 Linux (systemd)</summary>

```sh
curl -fSsL https://dl.fullbars.xyz/install.sh | sh
```

For Alpine/OpenRC, run the Linux installer from a root shell. See [docs/OpenRC.md](https://github.com/full-bars/urnetwork-3.23-fix/wiki/OpenRC).

</details>

<details>
<summary>🍎 macOS (launchd)</summary>

```sh
curl -fSsL https://dl.fullbars.xyz/install-mac.sh | sh -s -- install
```

</details>

<details>
<summary>🪟 Windows (PowerShell)</summary>

```powershell
irm https://dl.fullbars.xyz/install-win.ps1 | iex
```

Windows Defender may flag this one-liner. See the note below.

> [!NOTE]
> Windows Defender may flag the install one-liner and the downloaded binaries. Defender reports
> machine-learning heuristics (the `!ml` suffix). For the binaries we
> publish, these are false positives. Recent release pages record the scan results.
> If Defender blocks the one-liner, download the script, read it, and run it from disk.
> If Defender quarantines an extracted binary, allow it in Windows Security > Virus & threat
> protection > Protection history. Run both lines in PowerShell:
>
> ```powershell
> irm https://dl.fullbars.xyz/install-win.ps1 -OutFile "$env:TEMP\install-win.ps1"
> powershell -NoProfile -ExecutionPolicy Bypass -File "$env:TEMP\install-win.ps1"
> ```

<details>
<summary>The detections you may see, and what each one means</summary>

- `Trojan:Script/Wacatac.B!ml`, `Trojan:Script/Wacatac.C!ml`: Defender's machine-learning label for the PowerShell installer script. The script downloads and unpacks a remote payload.
- `Trojan:Win32/Wacatac.B!ml`, `Trojan:Win32/Wacatac.C!ml`: Defender's machine-learning label for files that look like a packed trojan. Our Go binaries are stripped, statically linked and unsigned, and that looks like a packed payload. B and C are different model generations, so one binary can show under both names. On some builds, `Trojan:Win32/Execution.A!ml` comes from the same family.
- `Trojan:Win32/Commando.A!ml`: fires on the download-and-run command line itself (the `irm ... | iex` one-liner). It is unrelated to the installed files. A remote script that is piped into execution looks like a trojan downloader to the model.
- `Trojan:Win32/Bearfoos.A!ml`: a behavioural label for scheduled-task activity. The installer registers Task Scheduler tasks: a weekly update task (on `latest` installs) and, if you accept auto-start, a logon task that starts the provider at login. A behavioural model cannot tell this apart from persistence malware.

</details>

</details>

<details>
<summary>🐋 Docker</summary>

```sh
docker pull ghcr.io/full-bars/urnetwork-3.23-fix:latest
```

</details>

<details>
<summary>🐋 Docker wrapper (optional but recommended for Docker deployments, to control your container)</summary>

```sh
curl -fSsL https://dl.fullbars.xyz/urnet-docker.sh | sh
```

</details>

<details>
<summary>🐡 FreeBSD (rc.d)</summary>

```sh
fetch -qo urnet-install.sh https://raw.githubusercontent.com/full-bars/urnetwork-3.23-fix/refs/heads/main/scripts/Provider_Install_FreeBSD.sh && \
  sudo sh urnet-install.sh install
```

The FreeBSD installer downloads the provider and installs an `rc.d` service. See [docs/FreeBSD.md](https://github.com/full-bars/urnetwork-3.23-fix/wiki/FreeBSD).

</details>

<details>
<summary>🐡 OpenBSD (rc.d)</summary>

Run this as a regular user with configured `doas` or `sudo` access.

```sh
ftp -o urnet-install.sh https://raw.githubusercontent.com/full-bars/urnetwork-3.23-fix/refs/heads/main/scripts/Provider_Install_OpenBSD.sh && \
  sh urnet-install.sh install
```

The installer installs the provider and an `rc.d` service managed by `rcctl`. See [docs/OpenBSD.md](https://github.com/full-bars/urnetwork-3.23-fix/wiki/OpenBSD).

</details>

### 2. Log in and start

Open a new terminal so the new commands are on your PATH. Then:

```bash
urnetwork auth        # paste your auth code
urnet-tools start     # macOS and BSD: urnet-tools restart
urnet-tools status    # is it running?
```

> [!NOTE]
> The Linux and Windows installers do not start the provider for you. The macOS, FreeBSD and OpenBSD installers do, before you log in, so a restart loads your login there. On Alpine (OpenRC), log in as the service user: `su -s /bin/sh urnet -c 'urnetwork auth <code>'`.

### 3. Add your proxies (optional)

Put one proxy per line in a text file, as `host:port` or `host:port:user:pass`:

```bash
urnet-tools proxy add ~/proxies.txt
urnet-tools proxy health
```

On Windows, use a Windows path: `urnet-tools proxy add "$env:USERPROFILE\Downloads\proxies.txt"`. More ways to load a list, including live URLs: [Adding Proxies](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Adding-Proxies).

**That is all.** The Linux installer also sets up a weekly automatic update (`urnet-tools auto-update off` turns it off). For a slower walkthrough, pick a guide: [🐣 Beginner](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Beginner-Guide) · [🧭 Intermediate](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Intermediate-Guide) · [🚀 Advanced](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Advanced-Guide)

## 🔧 Daily commands

| I want to... | Run |
| :--- | :--- |
| See if everything is fine | `urnet-tools status` (one screen: `--summary`) |
| Watch it live | `urnet-tools top` (`urtop` on Linux) |
| Read the logs | `urnet-tools logs` (`urlogs` on Linux) |
| Add proxies | `urnet-tools proxy add <file or URL>` |
| Find bad proxies | `urnet-tools proxy health` |
| Find out why proxies earn nothing | `urnet-tools proxy doctor` |
| Capture diagnostics for support | `urnet-tools diag` (add `--share` for a copy that is safe to send) |
| Remove dead proxies | `urnet-tools proxy remove-dead` |
| Cap how many proxies run | `urnet-tools proxy trim <count>` |
| See traffic totals | `urnet-tools usage` |
| Update | `urnet-tools update` |
| Move this node to another machine | `urnet-tools session save <file>`, then `session load <file>` there |

Every command and option: [urnet-tools reference](https://github.com/full-bars/urnetwork-3.23-fix/wiki/urnet-tools-Go). If one machine runs several providers, add `--unit`, `--user` or `--network` to say which one you mean.

Every command, with when to use it: [docs/Commands.md](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Commands).

## 🔎 Find an answer

| Question | Go to |
| :--- | :--- |
| It does not work. Where do I start? | [Troubleshooting](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Troubleshooting) |
| What does this log line mean? | [Log Message Reference](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Log-Message-Reference) |
| Why are my proxies dead, or show no UDP? | [Proxy Management](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Proxy-Management) |
| Can the provider follow a proxy list at a URL? | [Proxy URL Sources](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Proxy-URL-Sources) |
| Do I need IPv6? | [Dual-Stack](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Dual-Stack) |
| How do I tune a big server or a small VPS? | [Performance Tuning](https://github.com/full-bars/urnetwork-3.23-fix/wiki/High-Volume-Performance-Tuning) |
| Which setting or variable does that? | [Configuration](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Configuration) |
| Which ports must I open? | None to provide. The [extender role](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Extender) needs some. |
| How do I name my nodes on the dashboard? | [Node Identity](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Node-Identity) |
| How do I run several containers on one host? | [Multi-Container Scaling](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Multi-Container-Scaling) |

## 🐋 Docker

```bash
docker run -d \
  --name=urnetwork-provider \
  --pull=always \
  --restart=unless-stopped \
  --cap-add=NET_ADMIN \
  --cap-add=NET_RAW \
  --sysctl net.ipv4.ip_forward=1 \
  -e AUTH=authcode \
  -e AUTHCODE='YOUR_AUTH_CODE_HERE' \
  -e URNETWORK_PROFILE=auto \
  -e HOST_HOSTNAME=$(hostname) \
  -v urnetwork_data:/root/.urnetwork \
  -v /path/to/proxy.txt:/app/proxy.txt \
  ghcr.io/full-bars/urnetwork-3.23-fix:latest
```

The auth code works once. The first start swaps it for a login that is saved in the `urnetwork_data` volume, so keep that volume. Leave out the `proxy.txt` line if you have no proxies.

Manage the container from the host with `urnet-docker` (install it from the Docker wrapper section above). It takes most of the same commands:

```bash
urnet-docker status
urnet-docker proxy add ~/proxies.txt
urnet-docker logs
```

Compose, email login, RAM logs, live proxy URLs, automatic updates and the Pelican panel: [Docker Deployment](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Docker-Deployment).

## ₿ Get paid on Bittensor Subnet 25

> [!IMPORTANT]
> Most operators do **one thing, once**: sign a single wallet message from their own computer. Your nodes do not change. Start with the [Bittensor Quick Start](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Quick-Start).

Your recovery phrase never goes on a node, into a command or onto a website. Hotkeys, claim daemons, fleets and multiple operators are optional, and skipping them costs you nothing.

## 📚 All documentation

| | |
| :--- | :--- |
| **Install** | [Linux, macOS, Windows](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Installation) · [Alpine (OpenRC)](https://github.com/full-bars/urnetwork-3.23-fix/wiki/OpenRC) · [FreeBSD](https://github.com/full-bars/urnetwork-3.23-fix/wiki/FreeBSD) · [OpenBSD](https://github.com/full-bars/urnetwork-3.23-fix/wiki/OpenBSD) · [Docker](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Docker-Deployment) · [Pelican](pelican/README.md) |
| **Proxies** | [Adding](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Adding-Proxies) · [Managing](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Proxy-Management) · [URL sources](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Proxy-URL-Sources) · [IPv4 and IPv6](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Dual-Stack) |
| **Run** | [Commands](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Commands) · [urnet-tools](https://github.com/full-bars/urnetwork-3.23-fix/wiki/urnet-tools-Go) · [Configuration](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Configuration) · [HotSwap](https://github.com/full-bars/urnetwork-3.23-fix/wiki/HotSwap) · [Hot-Restart](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Hot-Restart) · [Node identity](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Node-Identity) · [Extender](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Extender) |
| **Scale and watch** | [Performance tuning](https://github.com/full-bars/urnetwork-3.23-fix/wiki/High-Volume-Performance-Tuning) · [Multiple containers](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Multi-Container-Scaling) · [Monitoring](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Monitoring) · [Diagnostics](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Diagnostics) |
| **Bittensor** | [Quick Start](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Quick-Start) · [Operations](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Operations) · [Glossary](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Glossary) · [Head tier](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Head-Tier) · [Claim daemons](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Claim-Daemons) · [Fleet](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Fleet) · [Fleet storage](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Fleet-Storage) · [Hotkey delegation](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Hotkey-Delegation) · [Multi-operator](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Multi-Operator) |
| **Help** | [Troubleshooting](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Troubleshooting) · [Log messages](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Log-Message-Reference) |
| **Project** | [Changelog](CHANGELOG.md) · [Fork changes](FORK_CHANGES.md) · [Project structure](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Project-Structure) · [CI checks](.github/CI.md) · [Wiki](https://github.com/full-bars/urnetwork-3.23-fix/wiki) |

<details>
<summary><b>Platforms and builds</b></summary>

- **Linux:** amd64, arm64 and 32-bit ARMv7 (not ARMv6), with systemd or OpenRC
- **macOS, Windows, FreeBSD, OpenBSD:** amd64 and arm64
- **Docker image:** amd64 and arm64
- **Engine:** UrNetwork v3.23 with the v2026 engine changes ported in. Go 1.27.5.

</details>

### Uninstall

<details>
<summary>Uninstall commands by platform</summary>

**🐧 Linux**

```sh
curl -fSsL https://dl.fullbars.xyz/uninstall.sh | sh
```

**🍎 macOS**

Do this by hand. See [docs/Installation.md](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Installation).

**🪟 Windows (PowerShell)**

```powershell
irm https://dl.fullbars.xyz/uninstall-win.ps1 | iex
```

**🐋 Docker**

```sh
docker rm -f <container> && docker rmi ghcr.io/full-bars/urnetwork-3.23-fix:latest
```

**🐋 Docker (management wrapper)**

```sh
rm /usr/local/bin/urnet-docker   # root install
rm ~/.local/bin/urnet-docker     # non-root install
```

**😈 FreeBSD and 🐡 OpenBSD**

Do this by hand. See the [FreeBSD Guide](https://github.com/full-bars/urnetwork-3.23-fix/wiki/FreeBSD#uninstall) or the [OpenBSD Guide](https://github.com/full-bars/urnetwork-3.23-fix/wiki/OpenBSD#uninstall).

</details>

---

<sub>A community-maintained URnetwork provider. Changes are developed and tested here before they reach Meso Miner. This is not the official upstream provider.</sub>
