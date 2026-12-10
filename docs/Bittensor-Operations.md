# Bittensor Subnet 25: Overview for Operators

> [!TIP]
> **Most operators can stop at the [Quick Start](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Quick-Start).** You sign one message from your own computer and your nodes keep running as they are. Everything below is background, or for people who want more.

> [!NOTE]
> Checked against upstream sn `6ba0e1fc`, server `e25b2419`, connect `4493953f` and sdk `a3048a4e` (2026-11-28), and against [upstream's notices](https://github.com/urfoundation/sn/tree/main/mainnet/notices/). Upstream is still changing the Bittensor side quickly. If a command prints something different from this page, trust the command.

## The short version

- URnetwork is **Subnet 25 (SN25)** on Bittensor. Your nodes can earn the SN25 token (alpha, branded $UR) on top of normal URnetwork earnings.
- You get paid by signing **one** consent with your Bittensor wallet (your coldkey). It covers nodes on your URnetwork account, now and later. A per-provider consent takes precedence for its node. A hotkey that auto-registers creates a separate account, which this consent does not cover.
- Check where you stand with `provider wallet status`. Words you do not know are in the [Glossary](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Glossary).

## Pool or head: which one am I?

| | Pool tier (almost everyone) | Head tier (optional, advanced) |
|---|---|---|
| What it is | Your nodes earn inside URnetwork's shared pool. | You get your own seat (UID) on the subnet. |
| What you do | Sign the consent once. | A long setup with keys, a fleet file, a burn and per-node binding. See [Head Tier](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Head-Tier). |
| How you are scored | By eligible completed usage. Validators use usage and measured quality to weight operator pools. | By how many different IP ranges (/29 IPv4, /48 IPv6) your nodes served traffic through. |
| How you are paid | Eligible earnings accrue by epoch (about 7 days). After settlement, a claim moves them to your wallet. | Paid directly to your hotkey every tempo (about 72 minutes). No claim. |
| Where the money waits | In the settlement vault contract (`STSettlementVault` for v1, `STSettlementVault2` for v2). | Nowhere. It is paid by the network. |
| Up-front cost | None. | A registration burn plus gas, and you can lose the seat. |
| Earnings promise | None is promised. A share that rounds to zero pays nothing. | None is promised. The seat can be lost. |

A node earns in only one tier at a time. A binding to a live head UID that is active at either epoch boundary excludes the node from that epoch’s pool payout. If the head seat is lost, the node can return to the pool.

## Claims, explained simply

Your pool earnings are credited to your coldkey. A **claim** is a small blockchain transaction that moves the credit into your wallet.

- Anyone can send the claim. The money always goes to your coldkey.
- **Optional.** You can wait until the balance is worth the gas fee.
- **Settlement v2** pays from epoch 4 onward. Epoch 3 committed no payout root. The recovered v1 funds were added to epoch 8 funding on December 3. Epoch 3's 4,132.72 α goes to providers by their epoch 3 usage. Epoch 1's 3,482.26 α is paid by epoch 8 usage. See the [recovery notice](https://github.com/urfoundation/sn/blob/main/mainnet/notices/2026-10-31-epoch-3-payout-recovery.md). In v2, credit **never expires**.
- **Settlement v1** covers the earliest epochs. Its mainnet policy keeps a claim open for 8 epochs (56 days) plus 1 epoch of grace. After that the policy's action is `carry_same_operator`. What that means for your own payout is not documented here, so claim v1 epochs within that window if they matter to you.
- The easiest way may be a claim button in the apps or on ur.io. The SDK the apps use now has a pool claim call. Whether the app you have shows a button is **unconfirmed**.
- Command-line claims exist for people who want automation. They need an EVM key with TAO for gas. See [Claiming by hand](#claiming-by-hand-advanced) and [Claim Daemons](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Claim-Daemons).

## Signing the consent (reference)

The Quick Start has the steps. In short:

```bash
provider auth                          # on your own computer; paste the code at the prompt
provider wallet sign <coldkey_ss58>    # opens a local page for your wallet extension
provider wallet status                 # confirm
```

Options:

- `provider wallet sign [<coldkey_ss58>] [--port=<port>] [--no-open]`. Leave the address out to choose the account on the page. The page itself is described in [the wallet-consent README](https://github.com/full-bars/urnetwork-3.23-fix/blob/main/scripts/wallet-consent/README.md).
- No browser: `provider wallet challenge <coldkey_ss58>` prints the exact text (it signs nothing). Sign it elsewhere, then run `provider wallet set <coldkey_ss58> --message="<text>" --signature=<hex>`. Quote the message: it contains spaces and shell-significant characters, and an unquoted copy is split or altered, which makes a valid signature fail verification.
- `provider wallet set <coldkey_ss58> --coldkey_seed_file=<path>` signs from a seed file. Use it only on your own computer, never on a node. The `provider` binary only checks the seed file's ownership and mode. `urnet-tools wallet set --coldkey_seed_file` prints a loud warning to stderr when the box looks like a fleet member, and then carries on. It never asks for confirmation and never refuses, with or without a terminal. The warning cannot be turned off. `urnet-tools wallet sign` is not gated: the seed stays in your extension.
- `--wallet-from-epoch=<e> --wallet-through-epoch=<e>` pick an exact window. The tool refuses a shortened window or a start more than two epochs ahead unless you set `URNETWORK_WALLET_ALLOW_ODD_INTERVAL=1`. These checks cannot prevent every gap. The window spans at most 65,536 epochs. A newer consent must start at a later epoch than the one it replaces.
- A consent for one node only (a per-provider consent) wins over the network consent for that node, and it is listed per client in `wallet status`.

The old unsigned request (`provide --wallet=...`, `wallet set --legacy-network-wallet`, `POST /sn/wallet`) is not a consent and is not paid. `--legacy-network-wallet` is a local CLI gate: it lets this client send the request, but it cannot make the platform accept it, and a direct `POST /sn/wallet` is not controlled by the flag at all. Without the flag the CLI refuses and the provider keeps providing. Do not use it.

Docker users: you do not change the container command for this. A Docker run that still passes `--wallet=<coldkey>` and `--legacy-network-wallet` can drop both.

## Other pages, only if you need them

- [Hotkey Delegation](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Hotkey-Delegation): for a hotkey-owned account that uses delegation, including one serving multiple operators.
- [Multi-Operator](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Multi-Operator): only when more than one operator is listed. Today there is one.
- [Claim Daemons](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Claim-Daemons): optional automatic claims.
- [Head Tier](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Head-Tier) and [Fleet](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Fleet): the advanced head-tier path.

## Claiming by hand (advanced)

You do not need this if you use the app button or wait. `provider claim` logs in with the token of a client that served traffic, because only such a client has a payout. Pass exactly one of:

| Flag | Credential |
|---|---|
| `--store-client=<key>` | One identity from `~/.urnetwork/.client_jwts.json`. The key is a proxy address or `direct`. |
| `--provider-jwt=<path>` | A client token in a file. |
| `--legacy-coldkey=<coldkey_ss58>` | The network token plus this coldkey. Only for an epoch without a provider artifact. |

To print the claim calldata without sending anything (safe, keeps keys off the node):

```bash
provider claim --store-client=direct --epoch=<epoch>
```

To submit it yourself, add `--rpc=<rpc_url> --key_file=<path>`. Add `--dry-run` to check without sending. `provider snclaim` is a low-level tool that takes the calldata (`provider snclaim --help` lists its commands, including `v2 status`, `v2 claim` and `v2 check`).

When the epoch is not final yet, `provider claim` says so in plain words. It names the epoch, its finalize block and the date that block is expected at 12 seconds a block, then the time from now. The block number is exact and the date is an estimate. Run the command again after that time.

## bind-head and unbind-head (old head-tier path)

`provider bind-head` and `provider unbind-head` are the head-tier path from before the `provider fleet` group. They are still in the binary, with their own `--key_file` flow, but **do not use them for new work**. Use `provider fleet` ([Fleet](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Fleet)). Their grammar is in `provider --help`:

```text
provider bind-head --manifest=<file> --hotkey_seed_file=<file> --valid_from_epoch=<n> --valid_to_epoch=<n> [--client_id=<hex16>] [--client_seed_file=<file>] [--rpc=<rpc_url>]... [--key_file=<key_file>] [--dry-run]
provider unbind-head --manifest=<file> --effective_epoch=<n> [--client_id=<hex16>] [--client_seed_file=<file>] [--rpc=<rpc_url>]... [--key_file=<key_file>] [--dry-run]
```

## Check head-tier status

Run `provider head-status --manifest=<file>` to check a fleet member. See the [fleet command guide](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Fleet#head-status) for flags and endpoint order. If you omit an endpoint flag, `provider head-status` reports `<VAR> holds no usable endpoint` when the corresponding variable contains only spaces. It uses the public list when that variable is unset or empty. A binding for an earlier or newer manifest generation or for a seat other than the registered one shows `Head tier:   no.` even if its first epoch is still ahead. If the chain holds a newer binding for this member of a registered fleet, `Next:` names the newer manifest generation and tells you to get the current manifest file and run the command again.

## The status dashboard (`sn-status`)

Optional. It is a read-only summary:

```bash
urnet-tools sn-status
urnet-tools sn-status --json
```

In Docker, run `docker exec <container> urnet-tools sn-status` for the same dashboard. Look for the `Wallet consent` line. A green line with your address and "in effect now" is what you want. Example shape, with placeholder values:

```text
  Provider:         urnetwork.service (State: /var/lib/urnetwork)
  Wallet consent:   5... (epochs N through M, in effect now)
  Subnet Epoch:     #<epoch>
  Claimable From:   about <date> UTC
  Contract:         0x... (Chain ID: 964)
```

When the epoch route publishes a settlement rpc url, `sn-status` also dates the current epoch's payout: under `Subnet Epoch` it prints `Claimable From: about <date>`. The block numbers are exact and the date is an estimate at 12 seconds a block. The line is also left out when the block read fails or the estimated date has already passed, and nothing else changes. The JSON document has the same value as `claimable_from`.

> [!NOTE]
> The "Global Rank" and tier lines on this screen are the URnetwork **bandwidth leaderboard**. They are **not** head-tier eligibility and have nothing to do with the Top 200 seats. Ignore them for Bittensor purposes. The `Coldkey source` line says where the coldkey came from. A wallet consent in effect takes priority over the last claim. `provider sn-status` keeps the coldkey from the last claim when the wallet consent window does not cover the epoch. The Go `urnet-tools sn-status` command still gives consent priority even outside its window. In both commands, a login-proof wallet fills in only when another source has supplied no coldkey.

## FAQ

### Do I have to do anything?
Run `provider wallet status`. If it shows a network consent in effect, you are done. If not, sign once from your own computer. See the [Quick Start](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Quick-Start). Nothing else is required, and your nodes keep providing either way.

### I linked my wallet on the website or in the app. Am I paid?
Not necessarily. The older "connect wallet" link is only a login proof, and payouts do not use it. A signed consent is what counts. Confirm with `provider wallet status`. If it says `NOT a consent`, sign once.

### Why did my browser wallet not pop up?
You probably ran the old unsigned path (`provide --wallet=`, `--legacy-network-wallet`). That sends an address without a signature, and without a signature nothing gets paid. Use `provider wallet sign`, which does open your wallet.

### What can the signature do?
It covers nodes on your URnetwork account, except where a per-provider consent takes precedence. Your recovery phrase never leaves the wallet extension, which shows exactly what it signs. The signature cannot move your funds. It decides which wallet gets paid.

### Do I need a UID to earn?
No. Pool operators have no UID. Only head fleets hold a seat.

### Do I need a hotkey?
Not unless you do the head tier or sign in with a hotkey.

### Do I need to renew the consent?
No. It lasts 65,536 epochs. Sign again only to change the wallet.

### What happens to claims while a claim daemon is stopped?
Nothing already signed is lost: signed entries are saved and finished after a restart. Unsigned settlement-v1 claims are different, because they stay subject to claimability and expiry rules while the daemon is stopped, so claim them inside their window. See [Claim Daemons](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Claim-Daemons).

### Is the head tier worth it?
For most operators, no. See [Head Tier](https://github.com/full-bars/urnetwork-3.23-fix/wiki/Bittensor-Head-Tier) for what it takes and its current status.

## Safety rules

1. Never put a token or seed in a command line where `ps` can show it.
2. Keep `~/.urnetwork/jwt` and any key files at mode `0600`.
3. Give each container its own volume so state does not get mixed up.
4. Seed files (coldkey, hotkey, client keys) belong on your own computer, never on a mining node. The tool never creates them for you.

## Third-party licenses

Provider builds statically link the vendored substrate RPC client. `THIRD_PARTY_LICENSES.md` lists every third-party component and its license. Inside `third_party/go-substrate-rpc-client`, the `gethrpc` package is LGPL-3.0 and the rest is Apache-2.0. The full source of the linked version is in this repository at the vendored path.
