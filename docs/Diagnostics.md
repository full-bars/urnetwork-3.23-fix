# Capture provider diagnostics

Use `urnet-tools diag` to capture evidence from a running provider without restarting it. For setup, see [Installation](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Installation).

```sh
urnet-tools diag
```

By default the capture is light. It takes grouped goroutine stacks, a heap profile as of the last garbage collection, a plain health verdict and text evidence (proxy counts, extender state, version and restart history, host facts, effective settings, one metrics snapshot, recent log lines). It does not force a garbage collection and does not take a CPU profile, so it is cheap and finishes in seconds.

```sh
urnet-tools diag --profile
```

Add `--profile` only when you need the deep capture. It forces one garbage collection before the heap profile and takes a 30 second CPU profile while the provider keeps serving. On a large provider that costs real CPU. The bundle is written under `<state dir>/diag/<UTC timestamp>/` through the owner-only control socket. No network port is opened.

Read `summary.txt` first. The verdict is at the top. Files in the bundle:

| File | What it is |
| :--- | :--- |
| `summary.txt` | Verdict, proxy counts and top error reasons, extender state, host facts, version and restart history, headline memory numbers |
| `heap.pb.gz` | Heap profile. Open with `go tool pprof -sample_index=inuse_space heap.pb.gz` |
| `goroutine.txt` | Goroutine stacks, grouped with a count per distinct stack |
| `cpu.pb.gz` | Only with `--profile`. Open with `go tool pprof cpu.pb.gz` |
| `logs.txt` | Last 3000 log lines, from at most the last 8 MiB of a log file, credentials removed, proxy addresses kept |
| `settings.txt` | Effective settings with their source, credentials removed |
| `metrics.txt` | One Prometheus metrics snapshot |
| `gossip-events.json` | Recent structured gossip events |
| `vitals.txt` | Vitals for the last 24 hours: memory, open files, load, goroutines and connections, with the time each peak happened. Written by the tool. |
| `tool-notes.txt` | Where the tool collected its log lines |

The vitals history comes from the running provider. If the provider does not answer, the tool reads its vitals segment files instead. The read is size-bounded and forces no garbage collection.

Treat the bundle as sensitive. Profiles can contain session tokens or other private data. Review it before sharing and use a private channel.

## Share a copy safely

```sh
urnet-tools diag --share
```

This also writes one archive next to the bundle: `<UTC timestamp>-share.tar.gz`. It is safe to send to someone else. Tokens, keys, passwords (including proxy user names and passwords), webhook URLs and client ids are removed. This server's own addresses and host name are replaced with stand-ins. Proxy addresses stay visible, host and port, in the local bundle and in the share archive, because finding a problem with one proxy needs the address. The heap and CPU profiles are left out of the archive, because they are dumps of process memory and cannot be scrubbed safely as text. The goroutine stacks are left out too, because they can carry credentials in locals. Only the known text files (summary, logs, settings, metrics, gossip events and tool notes) enter the archive.

The archive holds text files only: `summary.txt`, `logs.txt`, `host.txt`, `settings.txt`, `metrics.txt`, `vitals.txt`, `gossip-events.json` and `tool-notes.txt`, when the bundle has them. Profiles and raw history files are left out.

`urnet-docker diag` works the same inside a container. Flags such as `--profile` and `--share` are passed through.

## When the provider does not answer

A stuck provider is when evidence matters most. If the control socket does not answer, or the provider is not running, `urnet-tools diag` still collects what it can reach itself into `<state dir>/diag/<UTC timestamp>-stuck/`: recent logs, host facts, and the saved settings files. The summary says what is missing (profiles, live proxy counts, live extender state, metrics snapshot). No signal is sent and nothing is restarted.

## Running it with sudo

The bundle belongs to the account that owns the state directory. A `sudo urnet-tools diag` therefore collects only what that account may read itself:

- It follows no symlink in the state directory or on a log path.
- It skips a log file that only root can read. The journal is still read.
- It writes only to a bundle in `<state dir>/diag`. If that directory is a symlink, a stuck-provider bundle goes to the working directory, and the output says why.

If your `provider.log`, or the state directory itself, is a symlink, run `diag` as the provider user.

## Limits

The capture needs at least 512 MiB of free space on the state filesystem. Only one capture runs at a time. The provider keeps the five newest bundles and removes an incomplete capture if a hot swap interrupts it. The provider removes old bundles before it checks free space, so a capture that fails the space check can still delete an older bundle. Copy any bundle you want to keep to a private place first.

## What you see and what to do when it fails

Run `urnet-tools diag` as the user that runs the provider. On success it prints `Diagnostic bundle:` followed by a path, then the memory use, goroutine count and file names. With `--share` it also prints the `Share archive:` path.

| Message | What to do |
| :--- | :--- |
| `not allowed to open the control socket` | The socket is owner-only. Run the command as the provider user or with `sudo`. |
| `did not answer its control socket` | You get a stuck-provider bundle instead. Check `urnet-tools status`. A running provider whose socket does not answer is itself worth reporting. |
| `too old to know diag` | Run `urnet-tools update`, then `urnet-tools hotswap`, then run `diag` again. |
| `a capture is already running` | Wait for it to finish, then run `diag` again. |
| `not enough free space` | Free space on the state filesystem, or delete old bundles in `<state dir>/diag/`, then run `diag` again. |
