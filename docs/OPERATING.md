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

anvil rewrites `run/chain/anvil-state.json` in place, so a power cut during a
write can leave it empty. The stack unit keeps the last copy that parsed
beside it, `anvil-state.json.good`, at most a minute old. The next start puts
it back and says so in the journal; the blocks after the copy are lost.
Without a copy the unit restarts every 15 seconds and never comes up. After an
unclean shutdown, check:

```sh
systemctl --user show lunargw-stack.service -p ActiveState -p NRestarts
journalctl --user -u lunargw-stack.service -n 5 --no-pager
```

`cannot restart without .../anvil-state.json` means that the chain is gone,
and with it every balance. Copy `run/deploy` aside if you want the old
manifest, then [reset](#reset).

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
