# Fleet Storage Preparation

`fleet-mainnet-recovery/` and `fleet-native/` are the two private journal directories under the provider state directory. `provider fleet register` opens both directories. `provider fleet publish`, `bind` and `revoke` open `fleet-mainnet-recovery/` alone. All four mainnet writes refuse to create or infer storage. They require the owner-local durable-volume declaration passed via `--durable-volumes` and `--durable-volumes-sha256`.

`fleet-custody/durable-volumes.json` (schema `urnetwork-owner-local-volumes-v2`) is the combined declaration. `provider fleet storage` prepares both journal directories and writes that declaration offline on Linux. It reads no signing keys and opens no network connections.

> [!NOTE]
> `urnetwork-owner-local-volumes-v2` is for mainnet `provider fleet` writes only. Claim daemons require the separate `urnetwork-durable-volumes-v2` schema and refuse an owner-local declaration. See [Bittensor Claim Daemons](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Claim-Daemons#durable-volumes).

## Requirements

- **Operating system:** Linux. Non-Linux and non-macOS builds refuse preparation outright. APFS on macOS is unsupported.
- **Filesystem:** `ext4`, `xfs` or `btrfs`.
- **Available space and inodes:** at least 128 MiB (`134217728` bytes) of available space and `16384` available inodes on the target filesystem.
- **State directory:** `URNETWORK_STATE_DIR` (default `~/.urnetwork`) must already exist as a real directory beneath `--mount_path`. Use the same `URNETWORK_STATE_DIR` value on every later fleet write.
- **Empty journal roots:** `fleet-mainnet-recovery/` and `fleet-native/` must either not exist yet or be empty. Preparation creates fresh journals only. Existing mainnet journals must continue in place. To keep testnet records intact, point `URNETWORK_STATE_DIR` at a fresh directory.

## Three pinned steps

`request`, `plan` and `apply` are the three preparation steps. `request` starts from your operator assertions, evidence and `--mount_path`. `plan` takes the exact file path and `sha256:` digest printed by `request`. `apply` takes the exact file path and `sha256:` digest printed by `plan`. Each step writes one JSON document to stdout. `request` and `plan` print the next command hint to stderr. `apply` prints the `--durable-volumes`, `--durable-volumes-sha256` and `URNETWORK_STATE_DIR` flags to use on later fleet writes.

### 1. Request

`provider fleet storage request` records your operator assertions and writes a former-writer fence and member request for each journal under `fleet-custody/`. It enrolls nothing and does not check filesystem facts yet.

```bash
provider fleet storage request \
  --mount_path=/ \
  --filesystem_uuid=<lowercase-uuid> \
  --filesystem_type=ext4 \
  --former-writers-stopped \
  --no-previous-owner-state \
  --evidence="checked host: no other provider or fleet writer running"
```

Required flags:

| Flag | Meaning |
|---|---|
| `--mount_path=<path>` | Exact absolute mount point of the filesystem holding `URNETWORK_STATE_DIR`. |
| `--filesystem_uuid=<uuid>` | Lowercase UUID of that filesystem (for example from `findmnt -no UUID <mount>`). |
| `--filesystem_type=<type>` | Filesystem type: `ext4`, `xfs` or `btrfs`. |
| `--former-writers-stopped` | Operator assertion that nothing else writes these journal directories and no other machine signs with this fleet's keys. |
| `--no-previous-owner-state` | Operator assertion that these signers have no earlier mainnet fleet journal anywhere. |
| `--evidence=<text>` | Non-empty record of what you checked to state both assertions (at most 8,192 bytes). |

Files created under `URNETWORK_STATE_DIR`:

- `fleet-mainnet-recovery/` and `fleet-native/` (private `0700` directories)
- `fleet-custody/recovery/former-writer.json` and `fleet-custody/recovery/preparation-request.json`
- `fleet-custody/native/former-writer.json` and `fleet-custody/native/preparation-request.json`
- `fleet-custody/preparation-request.json` (cover request, schema `urnetwork-fleet-storage-request-v1`)

Stdout prints a JSON object with `path` and `sha256` for `fleet-custody/preparation-request.json`. Stderr prints the `provider fleet storage plan` command to run next.

### 2. Plan

`provider fleet storage plan` verifies the cover request and both member requests, checks the filesystem facts and admission floors, and stages a preparation plan for each member. Each generated plan is retained as exact bytes and reused on retries. Before publishing the cover plan, `plan` runs the same read-only preflight checks that `apply` runs. Neither journal directory is modified.

```bash
provider fleet storage plan \
  --request=/path/to/fleet-custody/preparation-request.json \
  --request-sha256=sha256:<request_sha256>
```

Files created under `fleet-custody/`:

- `fleet-custody/recovery/preparation-plan.json` (at most 1 MiB including trailing newline)
- `fleet-custody/native/preparation-plan.json` (at most 1 MiB including trailing newline)
- `fleet-custody/preparation-plan.json` (cover plan, schema `urnetwork-fleet-storage-plan-v1`)

Stdout prints a JSON object with `path` and `sha256` for `fleet-custody/preparation-plan.json`. Stderr prints the `provider fleet storage apply` command to run next. Repeating `plan` after a lost reply re-syncs and returns the same retained plan.

### 3. Apply

`provider fleet storage apply` validates every pinned input for both members before touching either journal directory. It checks both member plans, directory identities, former-writer fences (at most 64 KiB each), empty target roots, absent member destinations, the staged source census and the combined declaration path. If any preflight check fails, both roots stay untouched.

```bash
provider fleet storage apply \
  --plan=/path/to/fleet-custody/preparation-plan.json \
  --plan-sha256=sha256:<plan_sha256>
```

Once preflight passes, `apply`:

1. Enrolls `fleet-mainnet-recovery/` and `fleet-native/` through their own control journals (`preparation.jsonl`), writing each member's identity marker, root lease and member declaration.
2. Combines both member declarations into `fleet-custody/durable-volumes.json` (schema `urnetwork-owner-local-volumes-v2`).
3. Opens both roots read-only through the combined declaration to confirm admission before reporting success.

Stdout prints a JSON object (`schema: "urnetwork-fleet-storage-result-v1"`) with `plan`, `declaration` and `roots`. Stderr prints the exact `--durable-volumes` and `--durable-volumes-sha256` flags and `URNETWORK_STATE_DIR` value to pass on every `provider fleet register`, `publish`, `bind` and `revoke`.

> [!WARNING]
> Keep everything inside `fleet-custody/` intact after `apply` succeeds. Never restore `fleet-mainnet-recovery/`, `fleet-native/` or `fleet-custody/` from a backup. If `apply` is interrupted partway through, resume it by running the same `provider fleet storage apply` command with the same `--plan` and `--plan-sha256`. Do not delete `fleet-custody/` once an apply has started.

## Refusals and what to do

Every refusal leaves the journal directories untouched during preflight. Check the message below to see why the command stopped and how to recover.

| Refusal message | Cause | What to do |
|---|---|---|
| `fleet storage preparation requires the qualified Linux or macOS physical-custody profile` | Command ran on an unsupported OS (for example Windows or BSD). | Run `provider fleet storage` on a Linux host with `ext4`, `xfs` or `btrfs`. |
| `fleet storage request needs both --former-writers-stopped and --no-previous-owner-state` | One or both required assertion flags were omitted. | Verify that no other writer or earlier mainnet journal exists, then pass both flags. |
| `--evidence must say what you checked, in at most 8192 bytes` | `--evidence` was empty or exceeded 8,192 bytes. | Pass a concise description of what you checked. |
| `--mount_path "..." must be the absolute mount point` | `--mount_path` was relative or uncleaned. | Pass the canonical absolute mount point (for example `/` or `/var/lib/urnetwork`). |
| `the state directory <dir> is not below --mount_path <mount>` | `URNETWORK_STATE_DIR` is outside `--mount_path`. | Set `URNETWORK_STATE_DIR` to the physical path under `--mount_path`, and keep that value on every fleet write. |
| `the state directory <dir> must already exist as a real directory` | `URNETWORK_STATE_DIR` does not exist or is a symlink or file. | Run `mkdir -m 700 <dir>` or point `URNETWORK_STATE_DIR` at an existing real directory. |
| `<path> must be a private directory: chmod 700, or use another URNETWORK_STATE_DIR` | A custody or journal directory is a symlink, a file, or a directory with permissions other than `0700`. | Inspect `<path>` first (for example `ls -ld <path>`). Run `chmod 700 <path>` only if it is an existing real directory. If it is a symlink or file, point `URNETWORK_STATE_DIR` at a fresh state directory. |
| `<root> already holds files, so it can't be prepared as new` | `fleet-mainnet-recovery/` or `fleet-native/` is non-empty during `request`. | Do not re-prepare an existing mainnet journal. To isolate from testnet data, use a new `URNETWORK_STATE_DIR`. |
| `a request already exists. To use it: provider fleet storage plan ...` | `fleet-custody/preparation-request.json` already exists. | Run the printed `plan` command. To start over before any `apply` has run, remove `fleet-custody/` first. |
| `<path> already exists with other contents` | A custody file or cover file already exists with different bytes than the command wants to publish. | Inspect the file. Before any `apply` has run, remove `fleet-custody/` to start over. |
| `"<path>": give the absolute path` | `--request` or `--plan` was relative or uncleaned. | Pass the exact absolute path printed by the previous step. |
| `open <path>: ...` (for example `too many levels of symbolic links`) | A pinned input is a symlink (`O_NOFOLLOW` refuses it) or cannot be opened. | Pass the real file path generated by the previous step without a symlink. |
| `<path> is not a regular file` or `<path> is larger than 1048576 bytes` | A pinned input is a FIFO, directory, or other non-regular file, or exceeds the 1 MiB file limit. | Pass the unmodified regular file generated by the previous step. |
| `<path>: bytes differ from the accepted sha256: digest` | The file content does not match `--request-sha256` or `--plan-sha256`. | Re-check the exact path and digest from the previous step. Do not edit generated request or plan files. |
| `<path> is not a <schema> file` or `<path> has trailing input` | Wrong file passed (for example a request passed to `apply`), wrong schema, or extra bytes after the JSON object. | Pass the unmodified cover file from the preceding step. |
| `this prepares <req-root>, but fleet writes here open <root>` | `URNETWORK_STATE_DIR` changed between `request` and `plan` or `apply`. | Export the same `URNETWORK_STATE_DIR` that `request` used and re-run. |
| `<root> holds only a <kind> journal, as its one owner` or `the request for <root> names <got>, where the request command writes <want>` | A member request was edited to change its owner scope or custody file paths. | Use the unmodified request files created by `provider fleet storage request`. |
| `<root> reserves <bytes> bytes and <inodes> inodes, below the fleet floors of 134217728 bytes and 16384 inodes` | A member request lowered the byte or inode reserve below the fleet floors (including zero). | Use the unmodified request generated by `provider fleet storage request`. |
| `former-writer fence for <root>: ... is <n> bytes and the member apply reads at most 65536 of them` | A former-writer fence file exceeds the 64 KiB apply limit. | Regenerate the request with `provider fleet storage request` before any `apply` has run. |
| `former-writer fence for <root>: <path> must name this root and purpose...` | A former-writer fence file has mismatched root path, inode, purpose, assertions or evidence. | Regenerate the request with `provider fleet storage request` before any `apply` has run. |
| `<plan> names no request`, `is not a fresh preparation plan`, `was planned from another request`, `does not carry the accepted request`, `does not carry a complete plan identity`, `plans <n> owners...`, `plans an owner scope the request does not name`, or `source paths are duplicated` | A member or cover plan does not match the pinned request or failed strict plan validation. | Re-run with the unmodified plan produced by `provider fleet storage plan`. Before any `apply` has run, remove `fleet-custody/` and start over if the files are damaged. |
| `the plan for <root> is <n> bytes with its trailing newline, and its request admits <limit>` | The serialized member plan exceeded `MaxPlanBytes` (1 MiB). | Check for unexpected extra inputs or paths. Start over before any `apply` has run. |
| `<dir> changed since it was planned, so this plan can't be applied to it` | A planned directory changed inode, device, owner, group or mode after `plan` ran. | If only the permissions changed, run `chmod 700 <dir>` and retry. If the directory was replaced before any `apply` ran, remove `fleet-custody/` and start over. |
| `<dir> was planned and can't be observed now` or `<dir> can't be opened as a directory` | A planned directory was removed or replaced by a non-directory or symlink after `plan` ran. | Restore the original directory if possible, or before any `apply` has run remove `fleet-custody/` and start over. |
| `<root> is not empty and <control> records no progress from this plan` | Files appeared in `fleet-mainnet-recovery/` or `fleet-native/` after `plan` ran, and `apply` has not started on this plan. | Inspect and remove stray files from the fresh root if no journal belongs there, then re-run `apply`. |
| `<dest> already exists and <control> records no progress from this plan` | A member `identity`, `root.lease` or `durable-volumes.json` file was created after `plan` ran, before `apply` created its control journal. | Inspect where the file came from. If no apply has run, remove `fleet-custody/` and start over. |
| `<combined> already exists, and <root> holds no declaration from this plan's apply` | `fleet-custody/durable-volumes.json` exists before both member applies finished. | If the message says no apply has run yet, remove `fleet-custody/durable-volumes.json` and re-run the same command. If an apply has already started, do not remove `fleet-custody/`. Remove only `fleet-custody/durable-volumes.json` (if you did not remove any other file from `fleet-custody/`) and re-run the same `apply` command. |
| `the declaration does not admit <root>` | The post-apply read-only `OpenOwnerLocalVolume` verification failed on a prepared root. | Inspect the underlying error (mount, permissions, or filesystem state) before running any fleet write. |

## Related pages

- [Bittensor Fleet](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Fleet): full `provider fleet` lifecycle (`manifest`, `register`, `publish`, `bind`, `sign`, `status`, `revoke`).
- [Bittensor Head Tier](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Head-Tier): overview and current mainnet status.
- [Bittensor Claim Daemons](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Claim-Daemons#durable-volumes): the separate `urnetwork-durable-volumes-v2` declaration used by claim daemons.
- [Log Message Reference](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Log-Message-Reference#fleet-storage): stdout JSON shapes, stderr hints and refusal format strings.
