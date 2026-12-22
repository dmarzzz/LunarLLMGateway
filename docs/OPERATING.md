# Operate the local gateway

**Test money only.** This Linux prototype runs a private Anvil chain with mock
attestation. The operator can read prompts. For the separate Phala deployment,
see [PHALA.md](PHALA.md). On an existing installation, read [Upgrade](#upgrade)
before changing code or copying files.

## Start

From the checkout on the Linux host, install the [toolchain](BUILD.md#box-toolchain)
and start your model server. The default is Ollama serving `qwen2.5:7b`.
For another model, set `upstream_base`, `prices` and `tiers` in
[`deploy/local/keyd.json`](../deploy/local/keyd.json). Prices are USD per
million tokens. If the upstream requires a key, set `upstream_key_env` to the
name of the environment variable holding it.

```sh
git submodule update --init third_party/zkapi
bash scripts/onion-up.sh
bash scripts/stack-status.sh
```

Startup builds the fork, starts or restores the test chain, publishes three
onion services and checks them over Tor. Repeat `onion-up.sh` for a manual
restart or to apply config changes. Keep the entire `run/` directory private.
A failed vault check or mismatched database stops startup. Restore the
matching state before retrying.

For loopback clients only, run `bash scripts/build-zkapi.sh`, then
`bash scripts/chain-up.sh` and `bash scripts/stack-up.sh`. If Tor is already
up, use `bash scripts/onion-down.sh` to switch back. Both modes manage keys
at `http://127.0.0.1:18722`. Each new lease advertises one inference address,
so only one of the two client manifests works at a time.

## Status

```sh
bash scripts/stack-status.sh
source run/onion/onion.env
curl -fsS --socks5-hostname "$ONION_SOCKS" --cacert run/ca/ca.crt \
  "https://$ONION_SERVER/config.json" | jq .deployment_id
```

The first command checks local services, including challenger alarms,
serverd status and whether the upstream lists the configured models.
The second check fetches the manifest through Tor. Neither sends a chat.
**Do not accept deposits while the challenger is unhealthy.** It contests
exits made with an outdated balance.

Inspect `run/logs/<service>.log` locally. The times, sizes, key prefixes and
costs in `keyd.log` can identify activity. Keep logs private, monitor disk
usage and review the model server's own logging separately. Preserve
`onion-tor.log` and `onion-attest.log` while running, as startup reads them.

## Give someone access

Send exactly these three files over a trusted channel, with [USING.md](USING.md).

```sh
mkdir -p run/share
cp run/deploy/lunar-onion.json run/ca/ca.crt run/onion/mock-pubkey run/share/
```

The adjacent files include private keys. Never share entire directories.

### Fund a user

Use the address printed by the user's `lunarproxy deposit zkapi`. The public
test mnemonic below is for the local Anvil RPC only.

```sh
source deploy/local/chain.env
cast send --rpc-url "http://127.0.0.1:$ANVIL_PORT" --mnemonic "$ANVIL_MNEMONIC" \
  --mnemonic-index 1 0xUSER_ADDRESS --value 1ether
```

## Run as services

The included systemd user units assume `~/LunarLLMGateway`. Adjust the
working directory, script paths and PATH if needed. For startup at boot,
enable lingering for your account with `loginctl enable-linger "$USER"`.

```sh
install -Dm644 -t ~/.config/systemd/user deploy/local/systemd/*.service
systemctl --user daemon-reload
systemctl --user enable --now lunargw-stack.service lunargw-onion.service
journalctl --user -u lunargw-stack.service -u lunargw-onion.service -n 50 --no-pager
```

The stack unit watches the chain and operator processes. The onion unit
watches Tor, the onion edge, attestation and serverd's advertised URL.
They repair missing processes from the current checkout. **Avoid manual
start and stop scripts while the units run.** Apply changes with
`systemctl --user restart lunargw-stack.service lunargw-onion.service`.
Restarting Tor can leave clients with stale entry points for several minutes.

## Stop

For systemd, use
`systemctl --user stop lunargw-onion.service lunargw-stack.service`.
Use `disable --now` in place of `stop` to also prevent automatic startup.
For a manual installation, run the following in order.

```sh
bash scripts/onion-down.sh
bash scripts/stack-down.sh
bash scripts/chain-down.sh
```

This keeps the chain, ledger and onion keys. Back up `run/` as a unit while
stopped. Protect backups as carefully as the original keys.

## Getting paid, and what to keep safe

The vault contract and `keyd` are the same on this prototype and on Phala, so
the rules below hold for both. Here the money is Anvil test ETH. Paths that
start with `third_party/zkapi` are in the zkAPI fork at its pinned commit
`ed14d8a`, and `ZkApiVault.sol` is
`third_party/zkapi/protocol/contracts/src/ZkApiVault.sol`.

### When money reaches you

Settling a key moves no money. `serverd` signs the user's new balance, off the
chain, and the deposit stays in the vault. Three vault calls pay the treasury
address, and each is a transaction that someone has to send:

| call | who sends it | what the treasury gets |
|---|---|---|
| `mutualClose` (`ZkApiVault.sol:276-296`) | the user, when they withdraw with `serverd`'s clearance | the deposit minus the user's final balance, in the same transaction |
| `finalizeEscapeWithdrawal` (`ZkApiVault.sol:413-435`) | anyone, once an escape's challenge period is over (86,400 seconds here, 43,200 on Phala: `deploy/local/chain.env:39`, `deploy/phala/vault.sh:32`) | the deposit minus the escape's final balance |
| `claimExpired` (`ZkApiVault.sol:452-465`) | anyone, once the note is past its expiry | the whole deposit, including what the user did not spend |

Revenue therefore arrives when users leave or when their notes expire, not when
they chat. No call pays out what open notes have spent so far. If the transfer
to the treasury fails, the vault keeps the amount as arrears, and
`withdrawTreasuryArrears` sends it later (`ZkApiVault.sol:531-538,756-763`). The
owner changes the treasury address with `setTreasury` and, after a delay,
`acceptTreasury` (`ZkApiVault.sol:504-520`).

### Nothing sweeps expired notes

A note expires 30 days after its deposit, rounded up to the next midnight UTC
(`ZkApiVault.sol:54,258-261`; `NOTE_TTL_SECONDS` in `deploy/local/chain.env:40`
and `deploy/phala/vault.sh:33`). From then on it can no longer pay for a key
(`third_party/zkapi/protocol/rust/crates/zkapi-proof/src/groth16.rs:589-592`),
and `claimExpired` can send its whole deposit to the treasury.

No program in this stack calls `claimExpired`. The stack's signer refuses to
sign it: it signs three vault calls only, `challengeEscapeWithdrawal`,
`raiseEscapeConcession` and `retireClosedLeaf`
(`third_party/zkapi/docker/aws/signer/signer.mjs:10-22`). A sweep is a
transaction you send yourself from another funded key, with the note's number,
commitment, amount and expiry from its deposit event, which the indexer serves
(`third_party/zkapi/crates/zkapi-indexerd/src/http.rs:269-271`). The vault
refuses it while paused and for a grace period after an unpause
(`ZkApiVault.sol:455,884-890`). We have not run a sweep on either deployment.

Until someone sweeps it, the vault still accepts a withdrawal from an expired
note: neither `mutualClose`, nor the start of an escape, nor the withdrawal
proof checks the expiry (`ZkApiVault.sol:276-296,301-348`, `groth16.rs:806`). We
have not tested such a withdrawal. A sweep takes what the user had not spent as
well. [USING.md](USING.md#4-fund-and-chat) tells users the rule.

### The key store

`keyd` keeps every live key in one JSON file, `keys.json` in its state directory
(`run/keyd` here, the `keyd` volume on Phala). A record holds the key's hash,
name, limit, expiry and usage so far, never the key itself
(`internal/keyd/store.go:15,24-45`).

- **How it is written.** `keyd` rewrites the whole file for each new key, each
  charged request, each disable and each delete: a temporary file, fsync,
  rename, then fsync of the directory (`internal/keyd/store.go:105-156,195-240`,
  `internal/keyd/meter.go:149-162`). A new key is on disk before `keyd` hands it
  out (`internal/keyd/store.go:165-182`). The reservation of a request that is
  still running is kept in memory only (`internal/keyd/store.go:36,59-60`).
- **One writer.** `keyd` holds the keys in memory behind one lock and writes the
  file as a whole (`internal/keyd/store.go:47-57,113-119`). Nothing locks the
  file itself. Two `keyd` processes on one state directory would each write
  their own picture over the other's and each enforce spending caps on their
  own. Run exactly one per state directory ([DESIGN.md](../DESIGN.md)).
- **What losing it costs users.** The file matters for keys that are not settled
  yet; a settled key is deleted from it (`internal/keyd/store.go:217-240`). If
  it is lost, or replaced by an older copy that lacks those keys, `keyd` answers
  404 for them and `serverd` cannot read their usage
  (`third_party/zkapi/crates/zkapi-serverd/src/openrouter.rs:170-175,221-226`).
  After the key's settlement deadline `serverd` charges each such key its whole
  authorized budget, about $1 at tier 1, whatever the user spent
  (`third_party/zkapi/crates/zkapi-serverd/src/processor_v2.rs:2992,3053-3074`).
  The deadline is the key's expiry, plus 5 seconds of grace, plus 14,400
  seconds: 14,705 seconds after issue
  (`third_party/zkapi/crates/zkapi-serverd/src/processor_v2.rs:1054-1059`,
  `deploy/local/stack.env:21-23`).
  Until then that wallet waits for the settlement before it gets another key
  (`third_party/zkapi/zkapi-clientd/internal/zkapi/client.go:762-796`). An older
  copy that still holds a key reports its older, lower usage, and then you lose
  the difference.
- **Back it up only while stopped.** A copy of `keys.json` is always a complete
  snapshot, because of the rename. It is only right together with `serverd`'s
  database from the same moment. A copy taken while the stack runs can pair a
  key file and a ledger from different moments, which gives the losses above
  when it is restored. [Stop](#stop) first, then copy `run/` as a unit. On Phala
  the file is on the VM's encrypted disk and is gone when the VM is deleted
  (`deploy/phala/compose.yml:471-475`).

### Change a price

`keyd` reads its configuration once, when it starts
(`cmd/keyd/main.go:44-56`, `internal/keyd/server.go:52-54`). To change a price
here, edit `prices` in [`deploy/local/keyd.json`](../deploy/local/keyd.json) and
run the start script again, or restart the units. The script restarts `keyd`
because the content of its config file changed
(`scripts/stack-up.sh:173-191,215-230`). On Phala the prices are part of the
measured compose (`deploy/phala/compose.yml:70-81`), so a price change is a new
release ([PHALA.md](PHALA.md#upgrade)).

- The new price applies to requests that start after the restart. Keys issued
  before it keep their limit and their usage so far, which `keyd` loads from
  `keys.json` (`internal/keyd/store.go:59-96`).
- Nothing tells the client the price. `keyd` publishes models and tiers
  (`internal/keyd/policy.go:62-88`). Users read prices in
  [USING.md](USING.md#what-you-can-be-charged), which you change by hand.
- A restart gives requests in flight at most 10 seconds. `keyd` stops accepting
  and exits as soon as no request is in flight. If some are still running after
  10 seconds, it closes their connections and exits
  (`cmd/keyd/main.go:66-86`), and the stop script sends KILL after the same 10
  seconds (`deploy/local/stack.lib.sh:112-119`). A stream that is still running
  then is cut. Its reservation exists in memory only, so it is charged the full
  reservation if its handler settles before the process ends
  (`internal/keyd/proxy.go:220-225`) and nothing if it does not. The code does
  not decide which.
- A restart also makes a new key for rc5's encrypted chat and invalidates
  messages sealed to the old one (`internal/keyd/box.go:17-18`).

## Upgrade

Before switching from an older release that managed keys through the public
TLS or onion endpoint, **drain the old issuer**. Pause new requests and keep
the old serverd, keyd and their network path running until this prints
`true`. It checks both unsettled leases and pending key deletions.

```sh
curl -fsS http://127.0.0.1:18720/v1/dashboard/settlement \
  | jq -e '.counts | .pending == 0 and .pending_key_cleanups == 0'
```

[Stop](#stop) using the old scripts, back up state, update the checkout and
run `git submodule update --init third_party/zkapi`. Restart in the same
mode and verify [status](#status). If serverd refuses old leases, restore
the previous release and issuer settings to finish settlement. Do not
override the issuer check or delete the ledger.

If the vault contracts or proving setup changed, check compatibility before
upgrading. Have users withdraw before replacing a vault or onion addresses.
Wallet profiles pin the exact manifest. A changed manifest requires a new
profile. Distribute a new `ca.crt` or `mock-pubkey` whenever its key changes.

## Reset

**`bash scripts/chain-up.sh --fresh` deletes the test chain, balances, vault
secrets and settlement database.** Use it only for a deliberate reset after
stopping the gateway. Start the stack again and distribute the new manifest.
A reset cannot fix an unreachable RPC or recover a lost balance.

## Tests

Run integration tests when nobody else is paying. Concurrent leases can be
counted in the test results.

| Command | Effect |
|---|---|
| `bash scripts/e2e-tor.sh` | Tests deposit, chat, settlement and withdrawal on a manual onion stack |
| `bash scripts/e2e-tor.sh --against-running` | Tests the running systemd services |
| `bash scripts/e2e-tor.sh --crash-test` | Deliberately kills serverd on an isolated manual stack to test recovery |
| `bash scripts/e2e.sh --fresh` | **Erases the chain and every balance** for the [loopback suite](../tests/e2e/README.md). Run only on a disposable installation |

## Optional SSH helper

From another machine with SSH and rsync, set `OB_HOST` and optionally
`OB_DEST` (a directory relative to the remote home, default
`LunarLLMGateway`). A plain command leaves the remote source tree untouched.

```sh
export OB_HOST=your-gpu-box
scripts/ob 'bash scripts/stack-status.sh'
```

**`scripts/ob --sync 'bash scripts/onion-up.sh'` replaces remote source files
with the local working tree using `rsync --delete`.** Use a dedicated target
directory with the services stopped. It keeps `run/` and Cargo build output.
Initialize the local submodule first. Its commit must already exist on the
box or be fetchable from the published fork. A later service repair can
activate any copied changes.
