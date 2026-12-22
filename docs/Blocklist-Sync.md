# Blocklist Sync

This page is for maintainers. It explains how the built-in blocklist tables stay current and what to do when the sync stops.

## What the sync does

The provider ships two generated tables. `ip_security_cfaa_block.go` holds the CFAA block list, and `ip_blocker_block.go` holds the IP blocker list. Both are produced upstream. The `CFAA Blocklist Sync` workflow copies them into this repository.

The workflow runs twice a day, at 04:00 and 16:00 UTC. You can also start it by hand from the Actions tab.

| Step | What happens |
| :--- | :--- |
| Fetch | It reads both tables from the upstream main branch and counts the IPv4 and IPv6 prefixes. |
| Skip | If both tables are identical to ours, the run ends. |
| Format check | It runs our decoder and generator tests against the upstream tables. See below. |
| Commit | It commits the tables, signed, and pushes the commit to `main`. There is no pull request, because the tables are generated data and the format check already ran the decoder tests. |
| Notice | It posts the result to the maintainers' chat channel. |

## The format check

Upstream can change the table format and the decoder in the same window. If we copied only the tables, our decoder could not read them. The format check prevents that.

`.github/scripts/cfaa_format_check.sh <upstream-sha>` writes the upstream tables into the working tree, runs the tests, and then restores both table files from the index. Run it only in a clean, disposable checkout, because it discards unstaged edits to those two files. The tests are the ones that match this pattern:

```sh
go test -count=1 -run 'Blocker|Cfaa|CFAA|Packed|Generated|Provenance|Telegram|Reflector|Security' . ./blocker/...
```

If the tests pass, the sync goes on. If they fail, the sync stops before it commits anything. The script writes the failed tests and the recent upstream commits that touched the format code to `/tmp/cfaa_sync_info.json`, and the notice names them.

## Data set version and signed updates

Every upstream table carries a version, its generation time in unix seconds. The generated `ip_blocker_block.go` sets it through `init`, in the variable `blockerEmbeddedVersion`. `ip_blocker.go` declares that variable. If a copied table fails to build with `undefined: blockerEmbeddedVersion`, the decoder has lost the declaration.

The upstream blocker can also replace its tables with a signed network update. The code is in `ip_blocker_update.go` and `blocker/sign`. The public half of the production signing key is now compiled in, in `blockerUpdatePublicKeyHex`. An app that calls `NewBlockerUpdater` with `DefaultBlockerUpdateSettings` therefore fetches the update about once a day and verifies each file against that key. Nothing in this repository calls the updater yet, so the provider binary still reads only the embedded and synced tables. A malformed key trusts nothing, so `NewBlockerUpdater` returns nil and nothing is fetched. The sync copies only the two table files, so a key that upstream changes later does not reach this repository by itself.

The tables are as new as the last table commit upstream. Upstream can go several days without one. When this page was written, the last upstream table commit was from 2026-11-28, and the tables were generated on 2026-11-29. A run that finds identical tables ends without a commit.

## When the sync is blocked

A blocked notice means one of two things.

- **Upstream changed the format.** Our decoder in `ip_blocker.go` and our generator in `blocker/` must change first. The sync cannot do that. Port the decoder change, then run the sync again. The December 2026 change is an example. See "Data set version and signed updates" below.
- **Upstream shipped a table that its own tests reject.** For example, a table can list an address that is also a published Telegram call reflector. The Telegram tests fail on it. `CfaaReputationExemptAddrs` and `security/main.go` exclude exempt endpoints from generated reputation feeds, and `TestCfaaTableHoldsNoExemptAddr` verifies the embedded table holds none. Wait for upstream to fix the table, or report it to them. Do not copy the table by hand.

While the sync is blocked, the tables stay at the last refresh that passed. The provider keeps working. It only misses the newest entries.

## Checking a sync commit

A sync commit changes generated data only. A commit pushed by the workflow does not start the CI checks, so the format check is the test gate. To check a sync by hand, look at the table changes in the commit and run the test command above on it. If a sync commit is wrong, revert it like any other commit.

## Related files

| File | Purpose |
| :--- | :--- |
| `.github/workflows/cfaa-blocklist-sync.yml` | The workflow. |
| `.github/scripts/cfaa_format_check.sh` | The format check. |
| `.github/scripts/cfaa_sync.sh` | Writes the tables and makes the commit. |
| `.github/scripts/commit_sync.sh` | Puts the sync commit on `main`. |
| `.github/scripts/write_sync_info.sh` | Records the prefix counts and the upstream commit. |
| `.github/scripts/cfaa_sync_notify.py` | Posts the notice. |
