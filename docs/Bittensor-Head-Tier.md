# Bittensor Head Tier (Optional and Advanced)

> [!IMPORTANT]
> **Most operators should not do this.** Not doing it costs you nothing. A signed network wallet consent (see the [Quick Start](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Quick-Start)) lets eligible nodes earn in the pool. If you are not sure you want the head tier, you do not want it.

> [!NOTE]
> Checked against upstream sn `6ba0e1fc`, server `e25b2419`, connect `4493953f` and sdk `a3048a4e` (2026-11-28), and against [upstream's notices](https://github.com/urfoundation/sn/tree/main/mainnet/notices/). The numbers on this page come from the approved mainnet policy ([`deploy/mainnet/policy-v1.yml`](https://github.com/urfoundation/sn/blob/main/deploy/mainnet/policy-v1.yml) in sn) and those notices. Upstream still changes this area often, so read [Current status](#current-status) before you spend anything.

## Top 200 from the app

A network can claim a Top 200 spot from the URnetwork app. Its providers need no command for it, and the rest of this page (keys, manifest, burn, binding) is not for this route. Operators who hold their own fleet hotkey keep using the manual route below.

**What the provider does.** While the server says binding is closed, a provider only reads its network's payout consent and asks about once a week whether there is anything to do. While binding is open it asks a few times a day, at random times. The server chooses the devices, at most 7 for a fleet. A chosen provider signs its binding by itself with the client key it already holds, saves the result and sends the signature. The fleet hotkey is never on the host.

**What it checks first.** A provider signs only a binding that:

- names its own client id and client key,
- carries a valid hotkey signature,
- names a hotkey that the network's coldkey authorized for this deployment.

It pins a salted hash of the payout wallet the first time it sees the network's payout consent. It pins the hotkey the first time it sees one authorized. All slots of a running provider share one payout wallet pin for the same network. A new slot refuses a consent whose payout wallet differs from what a sibling slot already pinned until you run `provider fleet reset`. You can optionally set an expected payout wallet check with `urnet-tools fleet wallet set` (it reads the address from a hidden prompt or stdin and stores only a salted hash with mode `0600`). When set, the provider signs only when the consent matches that check. The provider reads the check again before each pin, signature and resend. `urnet-tools fleet wallet set` and `clear` take the same pin lock as the provider, so a change does not land during a commit. The provider does not follow a link to the check file, and it refuses a saved state file that is not a regular file. On a host running `--all-operators`, one payout wallet check in the main state folder covers every operator on the host. A changed payout wallet or hotkey stops all signing until you reset it, and the log says why without printing any wallet address. Use `urnet-tools fleet wallet check` to test whether an address matches the check or pin, and `urnet-tools fleet wallet status` to inspect pin status. It signs one binding for each generation. A restart sends the saved signature again. Auto-signing requires hot restart to stay enabled so client credentials remain on disk for `provider fleet leave`. Turning hot restart off stops new bindings from being signed.

**Commands.**

```
provider provide --no-fleet-auto-sign   # never ask for a binding, never sign one
provider fleet leave                    # back in the pool from the next epoch
provider fleet reset                    # accept a changed payout wallet or hotkey, or rejoin after leaving
urnet-tools fleet wallet status         # show payout wallet check and pin status
urnet-tools fleet wallet set            # set optional payout wallet check (prompt or stdin)
urnet-tools fleet wallet check          # test whether an address matches the check or pin
urnet-tools fleet wallet clear          # remove the optional payout wallet check
```

`URNETWORK_FLEET_AUTO_SIGN=0` is the same as `--no-fleet-auto-sign`. For a system service, put it in the service environment. A container takes it with `-e`. Every operator of `--all-operators` follows it.

**Wallet check rules.**

- Every saved slot of the same network is checked. A different payout wallet pin in any saved slot stops signing.
- The provider does not follow a link to `payout-wallet.json`. It refuses a saved state file that is not a regular file.
- `urnet-tools fleet wallet set` and `clear` take the same pin lock as the provider. The provider reads the check again before each pin, signature and resend.
- `provider fleet leave` and `provider fleet reset` leave a file they cannot read in place.

`provider fleet leave` disables local auto-signing first, then signs a revocation with the client key and sends it through URnetwork's relay for every reachable proxy and operator on the host. URnetwork does not touch and is not responsible for any user funds. If a proxy was removed while it still had saved binding history on disk, `leave` disables its local state and reports incomplete coverage. If some devices fail, such as behind a proxy that is down, run it again. A provider that left signs nothing more until `provider fleet reset`. `provider fleet reset` clears pins on reachable slots and on unreachable saved state files that belong to the network the host is signed in to, keeping signed history and leave state. It moves damaged state files aside. It reports a file it cannot read now or whose schema is newer and leaves that file in place. Run both commands as the user the provider runs as.

**State.** The provider saves its salted wallet pin, optional wallet check (`payout-wallet.json`) and signed bindings under `fleet-binding/` in its state folder (mode `0600`). Keep that folder. A host that loses its state folder, such as a container with no volume, gets a new client key and cannot end its old binding. The binding runs to its end.

## Should I even consider it?

Answer all five. One "no" means stay in the pool.

1. Do you control **many** public IP ranges that are distinct (different /29 for IPv4, different /48 for IPv6), stable and not shared with anyone else?
2. Are you willing to burn TAO for a seat you can lose, with no refund?
3. Can you keep seed files on your own computer and never on a node?
4. Can you re-sign every member's binding about every 3 months?
5. Does [Current status](#current-status) allow it for the build you run?

## What it is

Subnet 25 has 256 seats (called UIDs). URnetwork's whole pool uses one seat. Up to 200 more seats are for "head fleets" (the "Top 200", `maximum_head_fleets: 200` in the policy).

A fleet is one hotkey plus a list of your node identities bound to it. Validators measure how many **different public IP ranges** your bound nodes really served traffic through. The ranges are /29 for IPv4 and /48 for IPv6 (`egress_ipv4_prefix: 29`, `egress_ipv6_prefix: 48`). A range claimed by two fleets is split equally between them. How much traffic you carry does not matter. How many different ranges you cover does.

A fleet is paid directly by the network to its hotkey, every tempo (about 72 minutes). There is no claim step. A node earns in only one tier at a time:

- A bound node leaves the pool payout.
- If the fleet loses its seat, or a binding expires, its nodes can return to the pool. A binding active at either epoch boundary can exclude a node from that epoch’s pool payout.

## Who it is for

Operators with **many distinct, stable public IP ranges** that are not shared with other fleets and do not rotate. Upstream puts it this way: "A single residential provider scores about 1 prefix, so the head is in practice for operators of many routable IPs." Shared or rotating proxy exits are a poor fit: a shared range is split, and a rotating one does not stay yours.

## What it costs and requires

The live figures below are read from the chains by CI, so this page does not carry hand-maintained numbers. The bullets after the table explain what each figure means.

<!-- BEGIN SN25 LIVE NUMBERS (generated) -->
_Live values · last changed 2027-01-02 10:25 UTC · refreshed automatically_

| | Value |
|---|---|
| Fleet seat registration burn | 0.000512 TAO (~$0.07) |
| Burn floor | 0.0005 TAO (~$0.07) |
| Seats in use | 256 of 256 |
| Registration open | yes |
| Immunity after registering | 21,600 blocks (~3.0 days) |
| Tempo | 360 blocks (~72 minutes) |
| Gas price, chain 964 | 5.0 gwei (a plain transfer of 21,000 gas costs ~$0.02) |
| One node binding | 245,301 gas, about 0.001227 TAO (~$0.18) |
| Commitment oracle | address set, balance 0.1173 TAO (~$17), 80 transactions sent |
| Coordinator | not paused |
<!-- END SN25 LIVE NUMBERS (generated) -->

- **A registration burn.** Your fleet coldkey burns TAO to register the fleet hotkey's seat. The amount is live. `fleet register` reads it, prints it, and refuses above the limit you set with `--burn_limit_rao`. It only plans until you add `--apply`.
- **You can lose the seat.** Nothing reserves a place for head fleets. When the subnet is full, a new registration can remove the lowest-emission eligible seat that is past its immunity period. The live table above carries the current seat count and immunity length. A lost seat means the burn is gone.
- **Gas for each node you bind.** `fleet bind` sends one EVM transaction per node through a relayer key you fund. The other route is `fleet sign`, which signs locally and needs no relayer, and then you submit on the ur.io "Top 200" page. The server side of that page exists (`POST /sn/head/binding`). It is not confirmed that the page itself is live for operators.
- **Re-signing.** A binding lasts at most 12 epochs (`maximum_validity_epochs: 12`, about 3 months). Changes take effect from the next epoch.
- **Several keys**, all as files on your own computer:
  - a fleet coldkey seed (sr25519). It pays the burn. Keep it off every node.
  - a fleet hotkey seed (sr25519).
  - one **different** Ed25519 client key per bound node.
  - an EVM relayer key, only if you use `fleet bind` or `fleet revoke`.
- **A durable-volume declaration** for mainnet writes (see step 2).
- **Linux or macOS** for any command that reads a seed file. Seed files must be private files (mode `0600`).

## Order of steps

All commands below are in this build's `provider` program. Run them on your own computer, never on a mining node. Full flag details are on the [Fleet page](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Fleet).

0. **Keep the network consent signed.** It covers every node you do not bind, except a node with its own per-provider consent, which wins for that node.

1. **Write the manifest.** This is the fleet file. `provider fleet init` builds it for you and prints it on stdout, so redirect it to a file:
   ```bash
   provider fleet init --chain_id=964 --coordinator=<0xcoordinator> --netuid=25 --hotkey=<hotkey ss58> \
     --client_seed_file=$HOME/.urnetwork/.provider.key --client_id=<client_id> > fleet-manifest.json
   ```
   Add each other device with `--member=<client_id>:<client_key>`. The command reads the seed file only to derive the public client key, and never prints it. The fields are listed on the Fleet page under [The manifest](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Fleet#the-manifest): schema `urnetwork-fleet-manifest-v1`, chain 964 (mainnet), subnet 25, the coordinator address, the fleet id, the hotkey, a nonzero generation, and the members (`client_id` plus `client_key`, each used once). Then check it:
   ```bash
   provider fleet manifest --manifest=<path>
   ```
   It prints the canonical form, its commitment hash and the member count. Your file must match the canonical form byte for byte. Do not edit a manifest in place later: changing members means a new generation and a new publish.

2. **Register the seat.** Run it first as a plan, then again with `--apply`:
   ```bash
   provider fleet register --manifest=<path> --hotkey_seed_file=<path> --coldkey_seed_file=<path> --substrate=<ws_url> \
     --burn_limit_rao=<n> [--fee_limit_rao=<n>] \
     --mainnet-runtime-authority=<path> --mainnet-runtime-authority-sha256=<hex> \
     --durable-volumes=<path> --durable-volumes-sha256=sha256:<64 hex>
   ```
   The plan prints the live burn, your balances, the enforced limit and the quoted fee, and broadcasts nothing. The runtime-authority pair (`--mainnet-runtime-authority`, `--mainnet-runtime-authority-sha256`) and the durable-volume pair are needed for every mainnet write (`register`, `publish`, `bind`, `revoke`) and for mainnet `status`. Without the durable-volume pair a mainnet write stops early with `explicit durable-volume declaration and hash are required`.

3. **Publish the commitment.** This always writes. There is no plan mode:
   ```bash
   provider fleet publish --manifest=<path> --substrate=<ws_url> --hotkey_seed_file=<path> [mainnet flags as above]
   ```
   Publish again whenever the manifest generation changes.

4. **Bind each node.** Either send it yourself (`--dry-run` stops before sending):
   ```bash
   provider fleet bind --manifest=<path> --client_id=<hex> --client_seed_file=<path> --hotkey_seed_file=<path> \
     --valid_from_epoch=<e> --valid_to_epoch=<e> --rpc=<rpc_url> --relayer_key_file=<path> [--dry-run] [mainnet flags]
   ```
   Or sign locally and submit on the Top 200 page:
   ```bash
   provider fleet sign --manifest=<path> --client_id=<hex> --client_seed_file=<path> --hotkey_seed_file=<path> \
     --valid_from_epoch=<e> --valid_to_epoch=<e>
   ```
   The window from `valid_from_epoch` to `valid_to_epoch` can be at most 12 epochs.

5. **Check it.** This only reads:
   ```bash
   provider fleet status --manifest=<path> --client_id=<hex> --substrate=<ws_url> --rpc=<rpc_url> [mainnet flags]
   ```
   For a plain answer instead of chain fields, run the same check in words:
   ```bash
   provider head-status --manifest=<path> --client_id=<hex> [mainnet flags]
   ```
   Pass the node's own `--client_id`, so the command checks the binding of that node. Without it the command uses the identity in the state directory of the machine you run it on. On mainnet it also needs the reviewed runtime authority document and its hash (`--mainnet-runtime-authority=<absolute path> --mainnet-runtime-authority-sha256=<hex>`), like `fleet status`. Both endpoint flags are optional. Without them, the command reads `URNETWORK_SUBSTRATE` and `URNETWORK_RPC` as comma-separated endpoint lists. If you omit an endpoint flag, `provider head-status` reports `<VAR> holds no usable endpoint` when the corresponding variable contains only spaces. It uses the public list when that variable is unset or empty. It reports head-tier status, the registered seat and UID, the commitment and the binding window. A binding for an earlier or newer manifest generation or for a seat other than the registered one shows `Head tier:   no.` even if its first epoch is still ahead. If the chain holds a newer binding for this member of a registered fleet, `Next:` names the newer manifest generation and tells you to get the current manifest file and run the command again.

6. **Rebind before the recorded `valid_to_epoch`,** with a few days of margin. `provider head-status` prints the epochs left before renewal, so run it now and then. Put the date in your calendar when you bind. After a binding expires, the node can return to the pool when it is eligible.

## Leaving the head tier

Revoke each member at a future epoch:

```bash
provider fleet revoke --manifest=<path> --client_id=<hex> --client_seed_file=<path> --effective_epoch=<e> \
  --rpc=<rpc_url> --relayer_key_file=<path> [--dry-run] [mainnet flags]
```

Or let the binding run out at its `valid_to_epoch`. The node can return to the pool when it is eligible. A binding active at either epoch boundary can exclude it from that epoch’s pool payout. A per-provider consent takes precedence over the network consent. The burn is not refunded.

## What can go wrong

| Symptom | Cause | What to do |
|---|---|---|
| Your seat is gone after you paid the burn | A newer registration removed the lowest-emission eligible seat | Nothing recovers the burn. Your nodes are back in the pool. |
| `bind` reverts with `StaleCommitment()` | The commitment oracle has not copied your commitment to chain 964 yet. It does this by itself once the commitment is final. | Wait a few minutes and bind again. Do not try to mirror it by hand. |
| `register`, `publish` or `bind` refuses and names the document's runtime next to the chain's runtime | The authority document given is for another runtime | Fetch the document for the runtime the message names, check its SHA-256, and pass it. |
| The refusal says this build does not support the chain's runtime | The document matches the chain, but the build is older than the runtime | Install a newer provider build. A different document will not help. |
| A new device cannot bind to an old fleet | The commitment is older than 14 days (100,800 blocks) | Run `fleet publish` again. |
| `fleet status` says the commitment is untagged | It was published before the `urfleet1` format (2026-10-15) | Run `fleet publish` again. Old mirrored fleets keep binding only until about block 9,360,673. |
| The manifest is refused | A client key or client id is used twice, or the file is not in canonical form | Give each member its own key, and copy the form `fleet manifest` prints. |
| Your score is lower than your range count | Another fleet claims some of the same ranges, so they are split | Use ranges only you control. |
| A node dropped out of the head | Its 12-epoch window lapsed | Bind it again. It can return to the pool when eligible. |

## Timing

- **Register close to the epoch.** A seat with no emission can be taken by a new registration once its immunity ends, about 3 days after it registers. A binding starts no earlier than the next epoch. So register in the 3 days before the epoch your binding starts, and leave time to publish, wait for the mirror and bind before that epoch's first block. A binding that lands later waits for the next epoch.
- **Publish again after 14 days.** A commitment older than 100,800 blocks (14 days) cannot bind new devices. Publish again for that, and whenever you add devices.
- **Bind at most 7 devices.** The validator measures a fleet on its devices in the measured cohort, and at most 7 devices of each fleet get ahead into that cohort. A bound device the validator does not measure earns nothing at all.
- **Epoch 8 late window closed.** A binding signed with `--valid_from_epoch 9` that landed by block 9,615,060 (about November 29, 20:40 UTC) counted for epoch 8 from the block it landed in. A device bound in that window earned no epoch 8 pool share. Upstream's notice is [`mainnet/notices/2026-11-27-epoch-8-late-binding.md`](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-11-27-epoch-8-late-binding.md).
- **Capture the flag (first epoch not set yet).** From the first capture the flag epoch, the head's share of provider emission follows the capture the flag split. The [2026-12-01 notice](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-12-01-epoch-7-root-and-epoch-8-zero-price.md) says that epoch will be announced once its pool is registered on chain. Earlier notices said epoch 8. Rewards are paid in alpha, whose value changes and can fall. See [`mainnet/notices/2026-11-11-capture-the-flag.md`](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-11-11-capture-the-flag.md).

## Current status

> [!WARNING]
> As of upstream sn `6ba0e1fc` (2026-11-28):
> - **Binding is open.** Upstream opened Top 200 binding on 2026-11-17 ([`mainnet/notices/2026-11-17-top200-binding-open.md`](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-11-17-top200-binding-open.md)). The commitment oracle now copies each final commitment to chain 964 by itself.
> - **Runtime authority documents.** Mainnet writes need the reviewed fleet runtime authority document for the chain's runtime. Upstream publishes them in [`mainnet/fleet-runtime-authority/`](https://github.com/urfoundation/sn/tree/main/mainnet/fleet-runtime-authority/). Finney runs runtime 602 (checked 2026-12-27); upstream published `runtime-602.json` with SHA-256 `6e68768296018c75a16f9ad10a5f2bc7932fff502ec3ba6a4da2825199020b20`. Use the document for the current chain runtime, and check the hash before you use it. The fleet path reads the runtime and its transaction version from the document, so runtime 602 needs the 602 document. A new runtime still needs a document for that runtime.
> - **Fleet storage preparation is included.** On Linux, `provider fleet storage` (`request`, `plan`, `apply`) prepares the owner-local durable-volume declaration (`urnetwork-owner-local-volumes-v2`) required by mainnet writes. See [Fleet Storage Preparation](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Fleet-Storage). Mainnet fleet writes and `fleet status` require a reviewed authority document that matches the current runtime. `fleet manifest` reads offline.
> - **One client per provider install.** The provider keeps one `.provider.key` per state directory, and every proxy slot on it signs with that key, so one install can bind one member. A box that needs more members runs one install per member, each with its own `URNETWORK_STATE_DIR`. Per-slot keys are a design idea, not built.
> - **Proxy slots count like any provider.** Upstream withdrew its [2026-11-19 notice](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-11-19-proxy-slots-show-no-unit.md) on 2026-11-21 ([`mainnet/notices/2026-11-21-proxy-slots-count-again.md`](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-11-21-proxy-slots-count-again.md)).

If any of this is a problem for you, stay in the pool. You lose nothing.
