# 🐣 Beginner: 5-Minute Quick Start

> **Navigation:** [Guides Index](README.md) · **🐣 Beginner** · [🧭 Intermediate](intermediate.md) · [🚀 Advanced](advanced.md)

This guide gets you from zero to a running provider in about five minutes. No jargon, no decisions: just copy, paste, go.

---

## 1️⃣ What you need

- A computer or server running **Linux, macOS, Windows, or FreeBSD** with internet access
- An **auth code** (generate one from the [web dashboard](https://ur.io/app), the [ur.io site](https://ur.io/), or the URnetwork mobile app)
- A terminal (macOS/Linux/FreeBSD) or PowerShell (Windows)

That's it.

> [!TIP]
> **Need an auth code?** Generate one at [ur.io/app](https://ur.io/app), the [ur.io](https://ur.io/) landing page, or from the URnetwork mobile app. When generating via the web dashboard you can set expiration and usage limits; the mobile app and ur.io default to 5-minute expiration and single use. The auth code is a one-time token exchanged for a JWT — it's safe to type or paste in the terminal (unlike the JWT itself, which is stored on disk after authentication).

---

## 2️⃣ Install the provider

**Linux:**
```sh
curl -fSsL https://dl.fullbars.xyz/install.sh | sh
```

**macOS:**
```sh
curl -fSsL https://dl.fullbars.xyz/install-mac.sh | sh -s -- install
```

**FreeBSD:**
```sh
fetch -qo urnet-install.sh https://dl.fullbars.xyz/install-freebsd.sh && \
  sudo sh urnet-install.sh install
```

> [!NOTE]
> On standard FreeBSD 13/14, `fetch(1)` is in the base system, so you do not need to install curl first. curl and wget are optional. `sudo` is not in the base system either: if the host does not have it, use a root shell (`su -`) and, when needed, the override shown below. See the [FreeBSD Guide](../FreeBSD.md) for the rc.d service and the sysctl tuning.
>
> The installer never runs the service as root. From a direct root login with no `urnetwork` account it refuses, so create a non-root service account first (`pw useradd -n urnet -m`; the installer does not create one) and name it with `SERVICE_USER_OVERRIDE`:
>
> ```sh
> fetch -qo urnet-install.sh https://dl.fullbars.xyz/install-freebsd.sh && env SERVICE_USER_OVERRIDE=urnet sh urnet-install.sh install
> ```

**Windows (PowerShell, no admin required):**
```powershell
irm https://dl.fullbars.xyz/install-win.ps1 | iex
```

Windows Defender may flag this one-liner. See the note below.

> [!NOTE]
> Windows Defender may flag the Windows install one-liner, and it may flag the downloaded
> binaries. What we see are machine-learning heuristics (the `!ml` suffix), not signatures;
> for the binaries we publish they are false positives. Recent release pages record the scan
> results for the published binaries. If Defender blocks the one-liner, download the script,
> review it, and run it from disk instead. If Defender quarantines an extracted binary,
> allow it from Windows Security > Virus & threat protection > Protection history. Both lines
> go in PowerShell:
>
> ```powershell
> irm https://dl.fullbars.xyz/install-win.ps1 -OutFile "$env:TEMP\install-win.ps1"
> powershell -NoProfile -ExecutionPolicy Bypass -File "$env:TEMP\install-win.ps1"
> ```

<details>
<summary>The detections you may see, and what each one means</summary>

- `Trojan:Script/Wacatac.B!ml`, `Trojan:Script/Wacatac.C!ml`: Defender's machine-learning label for the PowerShell installer script fetching and extracting a remote payload.
- `Trojan:Win32/Wacatac.B!ml`, `Trojan:Win32/Wacatac.C!ml`: Defender's machine-learning label for files whose shape looks like a packed trojan. Our Go binaries are stripped, statically linked and unsigned, which reads as a packed payload. The B and C variants are different model generations, so one binary can be flagged under more than one name. `Trojan:Win32/Execution.A!ml` is another label from the same family on some builds.
- `Trojan:Win32/Commando.A!ml`: fires on the download-and-run command line itself (the `irm ... | iex` one-liner), not on the installed files. Fetching a remote script and piping it into execution reads as a trojan-downloader pattern to the model.
- `Trojan:Win32/Bearfoos.A!ml`: a behavioural label for scheduled-task activity. The installer registers Task Scheduler tasks — a weekly update task (on `latest` installs) and, if you accept auto-start, a logon task so the provider starts at login — and a behavioural model cannot tell that apart from persistence malware.

</details>

It will download the provider binary and set it up as a background service (systemd on Linux, an rc.d service on FreeBSD, launchd on macOS, a Task Scheduler task on Windows).

> [!NOTE]
> Download time varies by connection speed. You'll see progress messages as it runs.

---

## 3️⃣ Authenticate

> [!IMPORTANT]
> **FreeBSD, installed from a root shell:** the service runs as the account you named in `SERVICE_USER_OVERRIDE` (for example `urnet`) and reads its token from that account's `~/.urnetwork`. Authenticate as that account, then restart the service as root:
>
> ```sh
> su -l urnet -c '/usr/local/libexec/urnetwork-provider/bin/urnetwork auth <your-auth-code>'
> service urnetwork restart
> ```
>
> Running `urnetwork auth` as root saves the token in root's home, which the service never reads. Other systems: use the commands below.

Tell the provider who you are:

```sh
urnetwork auth
```

The command will prompt you to paste your auth code. Paste it and press Enter. The code won't appear on screen as you type/paste.

You can also pass the auth code directly:

```sh
urnetwork auth <your-auth-code>
```

> [!NOTE]
> If you already have a JWT on file, you'll be asked whether to overwrite it — type `y` and press Enter.

> ✅ A success message will appear confirming you're authenticated.

---

## 4️⃣ Start providing

On Linux and Windows:

```sh
urnet-tools start
```

On macOS, FreeBSD and OpenBSD the installer already started the service, before you signed in. Restart it so it uses your login:

```sh
urnet-tools restart
```

Your provider is now running and starting authentication.

---

## 5️⃣ Check that it's working

Watch the logs for a client ID to appear (one per authenticated proxy endpoint, plus the host IP itself):

```sh
urnet-tools logs
```

When you see a client ID logged, the provider has successfully authenticated with the backend signaling network and is ready to route traffic.

---

## ❓ What now?

- **Add your own proxy list** → see the [Intermediate Guide](intermediate.md)
- **Tune for performance** → see the [Advanced Guide](advanced.md)
- **Just let it run** → auto-update is on by default on Linux (systemd timer; `urnet-tools auto-update` to check or change the schedule) and Windows (`urnet-tools auto-update daily|weekly|monthly|off`). On FreeBSD, `urnet-tools auto-update weekly|monthly|off` maintains a crontab entry, and the FreeBSD installer installs the release `urnet-tools` binary that provides it, or stops if that binary's digest cannot be verified. On macOS there's no auto-update yet — run `urnet-tools update` yourself when a new version ships.

---

## Troubleshooting

| Problem | Solution |
|---------|----------|
| `curl: command not found` | Install curl (`apt install curl` on Debian/Ubuntu; macOS ships curl by default) |
| Auth code fails | The code may have expired (most auth codes default to 5-minute expiration). Generate a new one from [ur.io/app](https://ur.io/app), [ur.io](https://ur.io/), or the mobile app |
| Provider won't start | Run `urnet-tools status` to see any error messages |

---

> Next step: [🧭 Intermediate Guide: Custom Setup & Proxies →](intermediate.md)
