# Operating the gateway

How to run the prototype on orbital-one. For Phala, use
[PHALA.md](PHALA.md#9-operate).

Run every command from the root of this repository on your Mac.
`scripts/ob '<command>'` copies the tree to orbital-one and runs the command
there.

- `OB_NOSYNC=1` skips the copy. Use it when you only look or restart.
- The copy replaces the tree on the box with yours, except `run/` and build
  output. Do not run it from an old checkout, or from one where
  `third_party/zkapi` is empty: that deletes the fork's source on the box.
- `OB_HOST` and `OB_DEST` select another host or directory.

All state is in `~/LunarLLMGateway/run/` on the box. Nothing needs sudo.

## Two ways to run

| way | command | who can use it |
|---|---|---|
| onion | `onion-up.sh` | anyone with Tor, the manifest and the CA |
| loopback | `chain-up.sh`, then `stack-up.sh` | programs on the box only |

Paid requests work for one of the two at a time. **For users, run onion, and
then use only `onion-up.sh` to start, restart or repair.** It calls the other
scripts itself. On orbital-one it runs as [services](#run-as-services), which do
this for you.

## Start

Once, on a new box, install the tools in [BUILD.md](BUILD.md#box-toolchain).
Tor must be at `/usr/sbin/tor`, and Ollama must serve `qwen2.5:7b` on
127.0.0.1:11434. On your Mac, get this repository and the fork, which is a
submodule:

```sh
git clone https://github.com/dmarzzz/LunarLLMGateway.git
cd LunarLLMGateway
git submodule update --init third_party/zkapi
```

Then start. The `test` stops you if the fork is missing:

```sh
test -f third_party/zkapi/Cargo.toml && scripts/ob 'bash scripts/onion-up.sh'
```

`onion-up.sh` builds the fork, starts the chain and the stack, publishes three
onion services and waits until they answer over Tor. It prints the addresses. You
can run it again at any time: what is healthy and unchanged keeps running, only
serverd restarts.

The same in steps, without Tor:

```sh
scripts/ob 'bash scripts/build-zkapi.sh'
scripts/ob 'bash scripts/chain-up.sh'
scripts/ob 'bash scripts/stack-up.sh'
```

| script | what it does |
|---|---|
| `build-zkapi.sh` | builds the fork into `run/bin` |
| `chain-up.sh` | starts anvil and deploys the vault, or reuses the one that is there |
| `stack-up.sh` | starts indexer, signer, challenger, keyd, serverd, attest and edge |

**`chain-up.sh --fresh` deletes the chain and deploys a new vault. Every user's
balance is gone.** `scripts/e2e.sh` does the same.

## Run as services

Two systemd user units keep the onion way running, also after a crash or a
reboot (the box needs `loginctl enable-linger` once):

| unit | what it keeps running |
|---|---|
| `lunargw-stack.service` | the chain and the operator stack |
| `lunargw-onion.service` | our Tor, the onion edge, and serverd on the onion address |

Install or update them. This takes over from an `onion-up.sh` that you started by
hand, and returns when the onions answer over Tor:

```sh
scripts/ob 'install -Dm644 -t ~/.config/systemd/user deploy/local/systemd/*.service && systemctl --user daemon-reload && systemctl --user enable --now lunargw-stack.service lunargw-onion.service'
```

```sh
OB_NOSYNC=1 scripts/ob 'systemctl --user is-active lunargw-stack.service lunargw-onion.service'
OB_NOSYNC=1 scripts/ob 'journalctl --user -u lunargw-stack.service -u lunargw-onion.service -n 50 --no-pager'
```

While they run, **do not run the `-up.sh` and `-down.sh` scripts by hand**: the
services repair what you stop. Where this guide says `bash scripts/onion-up.sh`,
run this instead. It restarts both units and builds what changed:

```sh
scripts/ob 'systemctl --user restart lunargw-stack.service lunargw-onion.service'
```

For a block that also uses a `-down.sh` script or `--fresh`, stop the services
first, run the block, and start them again. To stop them, also at the next boot:

```sh
OB_NOSYNC=1 scripts/ob 'systemctl --user disable --now lunargw-onion.service lunargw-stack.service'
```

The onion addresses stay the same through all of this; their keys are in
`run/onion/hs-*`. The services never replace the vault. If the chain does not
come back from its state file, `lunargw-stack.service` fails and tries again
instead.

A repair leaves our Tor running, but a restart of either unit restarts it.
Someone who used the gateway shortly before then still has its old Tor entry
points. Their connections can time out for some minutes; after our restarts it
took one client 4 minutes and another more than 12. Restarting their own Tor
fixes it at once. So restart only when you need to.

A repair builds from the tree on the box. So a change that you copied there with
`scripts/ob` can go live at the next repair, not only at a restart.

## Status

```sh
OB_NOSYNC=1 scripts/ob 'bash scripts/stack-status.sh'
```

It prints one line per service, only reads, and exits with 1 if one is unhealthy.
It does not check Tor. For that, ask an onion for the manifest as a user would:

```sh
OB_NOSYNC=1 scripts/ob 'source run/onion/onion.env; curl -fsS --socks5-hostname "$ONION_SOCKS" --cacert run/ca/ca.crt "https://$ONION_SERVER/config.json" | jq .deployment_id'
```

The `challenger` line matters most. The challenger stops users who try to exit
with an old, higher balance. Do not accept deposits while it is down.

## Stop

If you [run the services](#run-as-services), stop those instead. Otherwise, in
this order:

```sh
OB_NOSYNC=1 scripts/ob 'bash scripts/onion-down.sh'
OB_NOSYNC=1 scripts/ob 'bash scripts/stack-down.sh'
OB_NOSYNC=1 scripts/ob 'bash scripts/chain-down.sh'
```

`onion-down.sh` waits until serverd has settled the open keys, up to 7 minutes.
Until then, `stack-up.sh` alone would refuse to start. The scripts stop only
processes that they started. State, keys and onion addresses stay.

To stop one service, name it, for example
`OB_NOSYNC=1 scripts/ob 'bash scripts/stack-down.sh keyd'`.

**After a crash or a reboot**, the services start by themselves. Without them,
start again with the command you use normally:

```sh
OB_NOSYNC=1 scripts/ob 'bash scripts/onion-up.sh'
```

## Give someone access

A user needs the manifest, the CA and the mock key. They get the source from
GitHub themselves.

```sh
mkdir -p run/share
scp orbital-one:LunarLLMGateway/run/deploy/lunar-onion.json run/share/
scp orbital-one:LunarLLMGateway/run/ca/ca.crt run/share/
scp orbital-one:LunarLLMGateway/run/onion/mock-pubkey run/share/
```

Send the three files over a channel that the user trusts, with a link to
[USING.md](USING.md). They hold no secrets. Never send anything else from
`run/ca` or `run/onion`: the private keys are next to these files.

### Fund a user

The chain's ETH is worth nothing. Put the address from the user's
`lunarproxy deposit zkapi` in place of `0xUSER_ADDRESS`:

```sh
OB_NOSYNC=1 scripts/ob 'source deploy/local/chain.env; cast send --rpc-url "http://127.0.0.1:$ANVIL_PORT" --mnemonic "$ANVIL_MNEMONIC" --mnemonic-index 1 0xUSER_ADDRESS --value 1ether'
```

The mnemonic is the published anvil test phrase. Never use it on a real chain.

## Logs

```sh
OB_NOSYNC=1 scripts/ob 'ls -l run/logs'
OB_NOSYNC=1 scripts/ob 'tail -n 50 run/logs/keyd.log'
```

Each service writes to `run/logs/<name>.log`.

**The rule: no prompt and no answer goes into a log.** `scripts/e2e.sh` puts a
marker in its prompts and fails if the marker is in any file under `run/`, other
than the test client's own transcript. Ollama is not started by us and logs
outside `run/`, so that test does not cover it. Check its settings yourself.

| log | what it holds |
|---|---|
| `keyd.log` | per request: time, first 8 characters of the key's hash, model, status, sizes, cost |
| `edge.log`, `onion-edge.log` | errors as fixed text. No URLs, no client addresses |
| `serverd.log`, `indexer.log`, `challenger.log`, `signer.log`, `anvil.log` | keys issued and settled, chain activity |
| `onion-tor.log` | Tor's notices |

**Do not publish or share these logs.** The times and sizes in `keyd.log` can be
matched with a user's network traffic.

Nothing rotates the logs, and they grow. To empty the big ones while they are in
use:

```sh
OB_NOSYNC=1 scripts/ob 'truncate -s 0 run/logs/keyd.log run/logs/anvil.log run/logs/serverd.log run/logs/indexer.log run/logs/challenger.log'
```

Leave `onion-tor.log` and `onion-attest.log` alone: `onion-up.sh` reads them.

## Change the model or the prices

Edit `deploy/local/keyd.json`. A model needs a price and a tier, and
`upstream_base` must point at the server that has it. That can be any server with
an OpenAI-style API, and `upstream_key_env` names the variable with its key if it
needs one. We have only run it with Ollama. Commit, then:

```sh
scripts/ob 'bash scripts/onion-up.sh'
```

## Rotate keys

Each block removes a key and starts again, which makes a new one. Requests in
flight fail. If you run loopback only, use `stack-up.sh` in place of
`onion-up.sh`.

| key | file | do users notice? |
|---|---|---|
| management key of keyd | `run/secrets/keyd.env` | no |
| challenge signer | `run/secrets/signer.env` | no |
| TLS keys | `run/ca/leaf.key`, `run/onion/leaf.key` | no |
| mock attestation key | `run/attest/mock_ed25519.key` | yes: new `mock-pubkey` |
| CA | `run/ca/ca.key` | yes: new `ca.crt` |
| onion keys | `run/onion/hs-*` | yes: new manifest and a new wallet profile |
| vault seeds, owner | `run/secrets/zkapi.env`, `operator.env` | cannot change; needs a new vault |

**Management key:**

```sh
OB_NOSYNC=1 scripts/ob 'rm run/secrets/keyd.env && bash scripts/onion-up.sh'
```

**Challenge signer.** The new account gets test ETH, and the challenger scans the
vault again from the start. Do it when no challenge is pending.

```sh
OB_NOSYNC=1 scripts/ob 'rm run/secrets/signer.env && bash scripts/onion-up.sh'
```

**TLS keys:**

```sh
OB_NOSYNC=1 scripts/ob 'rm run/ca/leaf.key run/onion/leaf.key && bash scripts/local-ca.sh && bash scripts/onion-up.sh'
```

**Mock attestation key.** Afterwards send users the new `mock-pubkey`.

```sh
OB_NOSYNC=1 scripts/ob 'bash scripts/stack-down.sh attest && rm run/attest/mock_ed25519.key && bash scripts/onion-up.sh'
```

**CA.** This makes new TLS keys too. Clients fail until they have the new
`ca.crt`.

```sh
OB_NOSYNC=1 scripts/ob 'rm run/ca/ca.key run/ca/ca.crt && bash scripts/local-ca.sh && bash scripts/onion-up.sh'
```

**Onion keys.** This changes the addresses, and so the manifest. A wallet refuses
a changed manifest for its profile. **Have every user withdraw first**, then:

```sh
OB_NOSYNC=1 scripts/ob 'bash scripts/onion-down.sh && rm -r run/onion/hs-rpc run/onion/hs-server run/onion/hs-keyd && bash scripts/onion-up.sh'
```

**Vault seeds and owner.** The vault has their public halves for good. New ones
mean a new vault, and everyone must withdraw first:

```sh
OB_NOSYNC=1 scripts/ob 'bash scripts/onion-down.sh && bash scripts/chain-up.sh --fresh && bash scripts/onion-up.sh'
```

## Upgrade the fork

The fork is `third_party/zkapi`, branch `lunar`. It is upstream plus a few small
commits.

1. Merge upstream. Keep `lunar` free of rebases, because this repository records
   its commits.

   ```sh
   git -C third_party/zkapi switch lunar
   git -C third_party/zkapi fetch https://github.com/ethereum/zkapi.git main
   git -C third_party/zkapi merge FETCH_HEAD
   ```

2. See whether the contracts or the proving setup changed. If this prints
   anything, the running vault may not fit the new code. Then plan for a new
   vault: users withdraw first, and step 5 needs `chain-up.sh --fresh` as in the
   block above.

   ```sh
   git -C third_party/zkapi diff --stat ORIG_HEAD HEAD -- protocol demo/contracts
   ```

3. Test. The last one takes about 36 minutes and uses a chain of its own.

   ```sh
   scripts/ob 'cd third_party/zkapi/zkapi-clientd && go vet ./... && go test ./...'
   scripts/ob 'cd third_party/zkapi && cargo test --locked -p zkapi-companion'
   scripts/ob 'bash scripts/build-zkapi.sh && cd third_party/zkapi && npm run test:e2e:v2'
   ```

4. Commit the new version here:

   ```sh
   git add -- third_party/zkapi
   git commit -m 'third_party: merge upstream zkapi'
   ```

5. Build and restart. What changed is restarted:

   ```sh
   scripts/ob 'bash scripts/onion-up.sh'
   ```

6. Publish the fork first, then this repository. In the other order, a fresh
   clone cannot fetch the submodule:

   ```sh
   git -C third_party/zkapi push origin lunar
   git push origin HEAD
   ```

7. If `zkapi-clientd`, the wallet or the proving setup changed, tell users to
   pull branch `lunar` and [build the client](USING.md#1-build-the-client) again.

`run/bin/VERSIONS.txt` and `zkapi-clientd version` name commit `cb8c379`, not
yours, and the build warns that the fork tree differs. Both are expected:
`build-zkapi.sh` compiles the files that `scripts/ob` copied, and uses the pinned
commit `ZKAPI_SHA` only to give the tree a git history. The sha256 sums in
`VERSIONS.txt` identify what was built.

`build-zkapi.sh` runs on the box only. Do not run it in your own checkout on
Linux: it resets the fork's branch to `ZKAPI_SHA`.

## Test the whole thing

| command | what it does | what it costs |
|---|---|---|
| `scripts/ob 'bash scripts/check.sh'` | gofmt, vet and Go tests | nothing |
| `scripts/ob 'bash scripts/e2e-tor.sh'` | deposit and chat over Tor, then a crash of serverd | needs `onion-up.sh` first. About 25 minutes; interrupts users for a moment |
| `scripts/ob 'bash scripts/e2e-tor.sh --against-running'` | the same against the running services, which must recover from the crash themselves | the same. Run it while nobody else pays, or their payments are counted too |
| `scripts/ob 'bash scripts/e2e.sh'` | deposit, chat, settlement and withdrawal on the box | **deletes the chain and all balances.** Run `onion-up.sh` afterwards |

## If something fails

| what you see | do |
|---|---|
| `port is held by a process that is not ours` | find the process on that port. The scripts never stop what they did not start |
| `missing .../run/bin/...` | `scripts/ob 'bash scripts/build-zkapi.sh'` |
| `anvil does not answer` | `OB_NOSYNC=1 scripts/ob 'bash scripts/chain-up.sh'` |
| serverd does not start after `stack-up.sh`, and onions were up before | it still has open keys from the onion address. Run `onion-up.sh` or `onion-down.sh`; both settle them |
| `the onions are not reachable over Tor` | run `onion-up.sh` again. New addresses can take some minutes to appear |
| local chat through `lunar.json` fails while the onions are up | expected. Use the onion manifest, or run `onion-down.sh` |
