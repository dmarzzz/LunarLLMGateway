# Running the gateway on Phala

The runbook for one LunarLLMGateway operator stack inside one Phala CVM: TLS
ends in the CVM, the model runs on a confidential H200, and
[lunar-verify](../cmd/lunar-verify/main.go) shows a user which code answers.

Written on 2026-12-18 for phala CLI 1.3.1. **Nothing here has run on Phala
yet.** The section [What was tested](#what-was-tested) says what did run and
where. The steps that spend money are marked **$**.

Pick the path first:

| path | machine | what you get | cost |
|---|---|---|---|
| rehearsal | CPU CVM, `tdx.medium` | everything but the model; a chat ends in a backend error | $0.116/h plus disk |
| production | GPU rental, H200 x1 | the full gateway | $5.50/h, $132 upfront |

Do the rehearsal first. It finds problems with images, env, TLS and attestation
for cents.

## What runs where

One file, [deploy/phala/compose.yml](../deploy/phala/compose.yml), wires the
services as `scripts/stack-up.sh` does.

| local process | service | difference on Phala |
|---|---|---|
| anvil (`chain-up.sh`) | `rpc` | Sepolia. nginx relays wallets to a public RPC, because anvil's admin calls would be public |
| indexer | `indexer` | 12 confirmations |
| db init | `db-init` | one-shot on every boot, never wipes |
| signer | `signer` | own network; the only holder of the challenge key |
| challenger | `challenger` | |
| keyd | `keyd` | upstream is vLLM |
| Ollama | `vllm` | Qwen2.5-7B-Instruct pinned by commit, served as `qwen2.5:7b` |
| serverd | `serverd` | |
| CONNECT shim (`onion-up.sh`) | `shim` | serverd reaches keyd's public name without leaving the CVM |
| attest | `attest` | dstack backend |
| edge | `edge` | the only published ports |
| Tor (`onion-up.sh`) | `onion` | three onion services |
| key and config generation | `init` | one-shot; makes the TLS, CA and onion keys inside the CVM |

The public URLs are `https://<app-id>-<port>s.<gateway>`:

| port | origin |
|---|---|
| 18711 | chain RPC |
| 18712 | server, `/config.json` (the manifest), proof files |
| 18713 | indexer |
| 18714 | keyd: inference and `/attestation` |
| 18715 | verifier |

**The `s` after the port matters.** It tells Phala's gateway to pass TLS through
to the CVM. Without it, TLS ends in Phala's gateway, which can then read the
traffic. Our ports speak TLS only, so a URL without the `s` gives an error
instead of working insecurely.

### What a user has to trust

- Intel TDX, NVIDIA confidential computing, and Phala's KMS, which holds the key
  of the CVM's disk.
- The code in the release: the compose text and the image digests are measured.
- Not measured: the values of the encrypted env. The operator knows the seeds,
  the management key and the challenge key, and chooses the RPC. By design, none
  of them gives access to prompts.
- An upgrade keeps the app id, the disk and the TLS key. The operator can
  therefore change the code behind the same URL. The compose hash changes when
  that happens, so users should verify again and not only once.

## Prerequisites

1. A Phala Cloud account with credit. An H200 needs $132 at once.
2. On the Mac: Node 24, Go, `jq`, `openssl`, `python3`. Docker is optional.
3. `scripts/ob` working. `run/bin/zkapi` on orbital-one, from
   `scripts/ob 'bash scripts/build-zkapi.sh'`.
4. A Sepolia RPC URL with your own provider key.
5. Two Sepolia accounts: a funded deployer, and a vault owner whose key is kept
   offline. The owner can pause the vault.
6. The repository at `github.com/dmarzzz/LunarLLMGateway`, and the commit of
   `third_party/zkapi` pushed to `dmarzzz/zkapi`. The image build checks out both.

Log in once. The CLI stores the token in your home directory; in scripts set
`PHALA_CLOUD_API_KEY` instead.

```sh
phala() { npx -y phala@1.3.1 "$@"; }   # used in all commands below
phala login
phala status
```

Run all commands from the repository root. `run/` is never committed, and
`scripts/ob` does not sync it.

## 1. Release

A tag starts `.github/workflows/images.yml`. It lints, builds six linux/amd64
images, pushes them to GHCR, and collects their digests.

```sh
git tag v0.1.0
git push origin v0.1.0
gh run watch
mkdir -p run/phala
gh run download RUN_ID -n release -D run/phala/release   # RUN_ID: gh run list -w images
```

Then make the six `lunar-*` packages public (GitHub, Packages, Package settings).
Users cannot audit images they cannot pull. While they are private, the three
`DSTACK_DOCKER_*` lines of `deploy/phala/env.example` must be in the env file; a
failed login stops the boot.

Write the compose files from the digests:

```sh
deploy/phala/render.sh       "$(find run/phala/release -name images.env)"   # run/phala/compose.yml
deploy/phala/render.sh --cpu "$(find run/phala/release -name images.env)"   # run/phala/compose.cpu.yml
```

`render.sh` is deterministic and refuses an image without a digest. Never deploy
the template itself.

## 2. Vault

`deploy/phala/vault.sh` deploys the vault on Sepolia and writes the env file. It
runs on orbital-one, spends Sepolia ETH once, and never repeats a broadcast.

Create the input file **on orbital-one**, so that the key is in no shell history:

```sh
ssh orbital-one
cd ~/LunarLLMGateway && umask 077 && mkdir -p run/phala/secrets
$EDITOR run/phala/secrets/deployer.env
```

```
DEPLOYER_PRIVATE_KEY=0x...
ZKAPI_RPC_URL=https://...
OWNER=0x...
TREASURY=0x...
```

Back on the Mac. The script waits for 64 confirmations, about 13 minutes, and a
cold build adds about 4, so run it where a dropped connection does no harm:

```sh
scripts/ob 'nohup bash deploy/phala/vault.sh > run/phala-vault.log 2>&1 < /dev/null &'
OB_NOSYNC=1 scripts/ob 'tail -n 20 run/phala-vault.log'
```

The last lines show the vault, the env file and the signer's address. **Send at
least 0.6 Sepolia ETH to the signer.** That is its gas limit times its fee cap
(12M x 50 gwei), and it refuses a challenge that it could not pay for. Then copy
the results and remove the deployer key:

```sh
(umask 077; mkdir -p run/phala/secrets
scp orbital-one:LunarLLMGateway/run/phala/lunar.json run/phala/
scp orbital-one:LunarLLMGateway/run/phala/secrets/phala.env run/phala/secrets/)
OB_NOSYNC=1 scripts/ob 'rm run/phala/secrets/deployer.env'
```

Back up `run/phala/secrets/` offline. The vault's public signing keys cannot be
changed, so a lost seed means a new vault.

**One CVM per vault, ever at the same time.** Two servers with two databases
would accept the same note twice, and two signers would fight over nonces. Do not
deposit during a rehearsal either: its database is lost with the CVM. To test
deposits, use a separate vault (move `run/phala` away on orbital-one and run
`DEPLOYMENT_ID=lunar-phala-rehearsal bash deploy/phala/vault.sh`).

## 3. Choose tls or onion

`LUNAR_ENDPOINTS` in the compose decides which URLs the manifest names:

- `tls` (default): the five passthrough URLs.
- `onion`: the onion services. Clients need Tor, and Phala's gateway sees no
  client address.

serverd has one inference base, so paid requests work on one of the two only. In
`tls` mode the onions still serve the manifest and the attestation. **Wallets pin
the manifest's bytes: choose before the first deposit.** To change the value,
edit the template, commit, and tag a new release, so that the published source
still renders to the deployed file.

## 4. Rehearsal on a CPU CVM ($)

`attest` uses `/v1/Attest` and `/v1/Info` of the guest agent, which exist from
**dstack OS 0.6.0**. Choose an image and keep its `os_image_hash`; users pin it.

```sh
phala os-images --prod
phala os-images --prod --json | jq '.. | objects | select(.os_image_hash?) | {name, os_image_hash}'
phala instance-types cpu
```

```sh
phala deploy -n lunar-rehearsal \
  -c run/phala/compose.cpu.yml -e run/phala/secrets/phala.env \
  -t tdx.medium --disk-size 40G --image IMAGE_NAME \
  --no-public-logs --no-public-sysinfo --listed --wait
```

- Logs are public by default, hence `--no-public-logs`. Leave the TCB info
  public: users and the Trust Center need it.
- `--listed` puts the app on the Trust Center.
- The CLI encrypts the env file on your machine for the CVM's key.
- Keep Phala's default pre-launch script. It sets `DSTACK_APP_ID` and
  `DSTACK_GATEWAY_DOMAIN`, without which `init` refuses to start.

Continue with [Check](#6-check) and [Verify](#7-verify), then
[delete the CVM](#10-teardown). The production CVM has another app id, so the
manifest and all URLs change. That is harmless while nobody has deposited.

## 5. Production on an H200 ($)

### Order the machine

In September our account could not order an H200 through the API or the CLI, so
use the dashboard: cloud.phala.com, GPU TEE, Start Building, Custom Configuration.

- 1x H200: 24 vCPU, 192 GB RAM, 141 GB VRAM, 1 TB disk.
- On-demand is enough for a test. A commitment is paid upfront for the full term.
- If the form offers an OS image, take 0.6.0 or newer. Our September rental ran
  0.5.9, on which `attest` cannot work. Ask Phala before you pay.
- Switch auto-renew off if you take a commitment.

Plan a day for provisioning. We waited up to 31 hours.

### Attach the stack

```sh
phala cvms list
export CVM=THE_UUID
phala cvms get "$CVM" --json | jq .     # check the OS image version
phala deploy --cvm-id "$CVM" \
  -c run/phala/compose.yml -e run/phala/secrets/phala.env \
  --no-public-logs --no-public-sysinfo --listed --wait
```

The first boot pulls the vLLM image and 15 GB of weights. Until that is done,
everything but chat works.

## 6. Check

```sh
export CVM=THE_UUID
phala ps "$CVM"
```

`init` and `db-init` must have exited with 0, and everything else must be
healthy. The limits before a container counts as unhealthy are long: 15 minutes
for `indexer`, 30 for `vllm`. Container names are `dstack-<service>-1`:

```sh
phala logs dstack-init-1 --cvm-id "$CVM" -n 50
phala logs dstack-challenger-1 --cvm-id "$CVM" -n 50
phala logs --serial --cvm-id "$CVM" -n 100      # when no container starts
```

| check | expected |
|---|---|
| `dstack-challenger-1` log | `deployment verified`, then no errors |
| `dstack-signer-1` log | `"status":"listening"` and `"warnings":[]` |
| `dstack-vllm-1` log | the model is loaded |

**The challenger must be healthy before you publish the manifest or anyone
deposits.** Without it, a user can exit with an old, higher balance.

From outside, with the app id and gateway domain that `phala cvms get` shows:

```sh
export APP=THE_APP_ID GW=THE_GATEWAY_DOMAIN     # e.g. dstack-pha-usc2.phala.network
url() { echo "https://$APP-$1s.$GW"; }

# The CVM's own CA: the second certificate of the chain.
H=$APP-18714s.$GW
openssl s_client -connect "$H:443" -servername "$H" -showcerts </dev/null 2>/dev/null \
  | awk '/BEGIN CERT/{n++} n==2' | sed -n '/BEGIN CERT/,/END CERT/p' > run/phala/ca.crt
grep -c 'BEGIN CERT' run/phala/ca.crt           # must print 1

curl -fsS --cacert run/phala/ca.crt "$(url 18712)/config.json" -o run/phala/manifest.json
curl -fsS --cacert run/phala/ca.crt "$(url 18712)/health" | jq .
curl -fsS --cacert run/phala/ca.crt "$(url 18713)/health" | jq .
curl -fsS --cacert run/phala/ca.crt "$(url 18714)/v1/models" | jq .
curl -fsS --cacert run/phala/ca.crt "$(url 18711)/" -H 'content-type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}'   # 0xaa36a7
```

Until [Verify](#7-verify) passes, this CA is only what the network gave you.

On the GPU machine, also check that the GPU is in confidential mode. The `vllm`
log shows the GPU; `nvidia-smi conf-compute -q` must report `CC State: ON`, but
production images have no shell, so ask Phala for the NVIDIA attestation of the
rental. lunar-verify covers the CPU side (TDX) only.

## 7. Verify

### Publish the release's identity (operator)

Users pin two hashes: the app-compose (our compose plus Phala's settings) and the
OS image.

```sh
curl -fsS --cacert run/phala/ca.crt "$(url 18714)/attestation?nonce=$(openssl rand -hex 32)" \
  | jq -j .dstack.app_compose > run/phala/app-compose.json
shasum -a 256 run/phala/app-compose.json        # the compose hash
jq -r .docker_compose_file run/phala/app-compose.json | diff - run/phala/compose.yml
```

The diff must be empty, apart from blank lines at the end. For a rehearsal,
compare with `compose.cpu.yml`. Read the other fields too, above all
`pre_launch_script`: it runs inside the CVM and is measured like the compose.

Attach `app-compose.json`, `images.env` and the OS image hash to the GitHub
release. Publish the hash from step 4, not one copied from the running CVM.

### Trust Center

Open `https://trust.phala.com/app/<app-id>`. It checks the quote, the OS and the
compose hash. It does not know our manifest or TLS key, which is why
lunar-verify exists.

### lunar-verify (operator and every user)

A user needs this repository at the release tag, `app-compose.json` and the OS
image hash from the release, plus `ca.crt` and `manifest.json` fetched as in
[Check](#6-check). Run the quote verifier on your own machine:

```sh
docker run --rm -d --name dstack-verifier -p 127.0.0.1:8080:8080 \
  ghcr.io/dstack-tee/dstack-verifier:0.6.7@sha256:958fcc04e96d6f0325b53a03a3e7177df5d38c6cf13882b2c7ee60ac64d4d78e

go run ./cmd/lunar-verify --url "$(url 18714)" \
  --ca run/phala/ca.crt --manifest run/phala/manifest.json \
  --verifier-url http://localhost:8080 \
  --app-compose run/phala/app-compose.json --os-image-hash OS_IMAGE_HASH \
  --timeout 300s
```

`go run` reports every failure as exit code 1. For scripts, build the binary with
`go build -o run/bin/lunar-verify ./cmd/lunar-verify`:

| exit | meaning |
|---|---|
| 0 | verified: the quote, the code, the OS, the manifest and the TLS key |
| 1 | a check failed. Do not send prompts |
| 2 | wrong usage |
| 3 | consistent but **not verified**: no verifier, or a hash was not pinned |

If only the TCB status fails, read the advisories before you use
`--allow-tcb-status`. To check that the pinned compose is our source, a user runs
`render.sh` at the tag with the published `images.env` and repeats the diff above.

In onion mode the expected key is the onion address itself:

```sh
ONION=$(jq -r .privacy_mode.issuer_url run/phala/manifest.json | sed 's|https://||')
python3 -c 'import base64,sys; sys.stdout.buffer.write(base64.b32decode(sys.argv[1][:56].upper())[:32])' \
  "$ONION" > run/phala/onion.pub
HTTPS_PROXY=socks5://127.0.0.1:9050 NO_PROXY='' go run ./cmd/lunar-verify \
  --url "https://$ONION" --onion-pubkey run/phala/onion.pub \
  --ca run/phala/ca.crt --manifest run/phala/manifest.json \
  --verifier-url http://localhost:8080 \
  --app-compose run/phala/app-compose.json --os-image-hash OS_IMAGE_HASH --timeout 300s
```

## 8. Use it

Clients use our `zkapi-clientd` and an unmodified lunarproxy, exactly as
`scripts/e2e.sh` does (`scripts/e2e-tor.sh` in onion mode). Only the two values
of the lunarproxy `--env-file` differ:

```
ZKAPI_DEPLOYMENT_MANIFEST=/path/to/manifest.json
SSL_CERT_FILE=/path/to/ca.crt
```

The wallet pays in Sepolia ETH. Make one deposit, one chat and one withdrawal
yourself before you give the manifest to anyone else.

## 9. Operate

### Watch

Daily: `phala ps`, the challenger's log, the signer's balance (0.6 Sepolia ETH),
the balance of the Phala account, and the disk:

```sh
cast balance --ether SIGNER_ADDRESS --rpc-url https://ethereum-sepolia-rpc.publicnode.com
phala cvms get "$CVM"
```

### Upgrade

Tag, download and render as in [Release](#1-release), then:

```sh
phala deploy --cvm-id "$CVM" -c run/phala/compose.yml -e run/phala/secrets/phala.env --prepare-only
phala deploy --cvm-id "$CVM" -c run/phala/compose.yml -e run/phala/secrets/phala.env \
  --no-public-logs --no-public-sysinfo --listed --wait
```

`--prepare-only` changes nothing and prints the new compose hash. The update
restarts the containers and ends requests in flight; chat is down until vLLM has
loaded the model again. The app id, volumes, keys and manifest stay, so wallets
go on working. Check the challenger first, then publish the new
`app-compose.json`: until you do, lunar-verify fails for users, as it should.

To roll back, deploy the previous release's compose in the same way. Never move
to another vault in place: `db-init` refuses a database of another vault. A new
vault gets a new CVM.

### Change the encrypted env

```sh
$EDITOR run/phala/secrets/phala.env
phala envs update "$CVM" -e run/phala/secrets/phala.env
```

This replaces the whole set, so always pass the complete file. The compose hash
does not change.

| value | can it change? |
|---|---|
| `ZKAPI_RPC_URL`, `PUBLIC_RPC_URL`, `KEYD_MANAGEMENT_KEY` | yes |
| `ZKAPI_CHALLENGE_PRIVATE_KEY` and `_SENDER` | yes, together; fund the new account first, and not while a challenge is pending |
| `ZKAPI_STATE_SEED`, `ZKAPI_CLEAR_SEED` | never; the vault has their public keys |
| `LUNAR_MANIFEST_B64`, `LUNAR_TRUSTED_B64` | never after the first deposit |

## 10. Teardown

Deletion is final. The server's database, the TLS key and the onion keys exist
only on the CVM's disk, and the production OS has no shell to copy them out. For
a rehearsal without deposits, go straight to step 5.

1. Tell users to withdraw, with a date. They can also exit on chain without us.
2. **Do not pause the vault to stop new deposits while users are leaving.** A
   pause also blocks their exits, for up to 7 days.
3. Keep the stack running until the exits are done: up to 4 h 5 min for the last
   leases to settle (14705 s), then 12 h of challenge period for each escape
   (43200 s). The challenger is needed for all of it.
4. Keep `run/phala/secrets/` until the vault is empty.
5. Delete the machine:

```sh
phala cvms delete "$CVM" --force
phala cvms list
```

6. For a GPU rental, also check in the dashboard that the rental itself has
   ended and that auto-renew is off. Look at the balance again the next day.

`phala cvms stop` is not a teardown: a CPU CVM's disk is still billed, and a GPU
rental cannot be paused.

## Costs

From cloud.phala.com/about/pricing on 2026-12-17. Check again before you order.

| H200 x1 | rate | charged upfront |
|---|---|---|
| on-demand | $5.50/h | 24 h minimum: $132, then per minute |
| 30 days | $5.00/h | $3,600 |
| 180 days | $4.40/h | $19,008 |

| CPU CVM | vCPU / RAM | rate |
|---|---|---|
| `tdx.small` | 1 / 2 GB | $0.058/h |
| `tdx.medium` | 2 / 4 GB | $0.116/h |
| `tdx.large` | 4 / 8 GB | $0.232/h |
| `tdx.xlarge` | 8 / 16 GB | $0.464/h |

CPU CVM storage costs $0.000139 per GB and hour, about $0.10 per GB and month,
with a 20 GB minimum, also while stopped. A two-hour rehearsal on `tdx.medium`
with 40 GB costs about $0.25.

There are no refunds. A commitment renews unless auto-renew is off. A machine
that is still booting after 40 minutes (3 hours for a GPU) starts to be billed.

## Gotchas

From our September run:

- **The default URL ends TLS in Phala's gateway.** Our verifier failed on exactly
  that. Always use the `s` URLs.
- **Billing goes on after the 24 h reservation.** The machine keeps running and
  costs $5.50/h until it is deleted. Set yourself a reminder when you order.
- **The disk fills up.** We filled 985 GB. Container logs are capped in the
  compose, and dstack 0.4.2+ prunes old images after a successful start. Watch
  the disk after model changes anyway: the `models` volume keeps old weights.
- **`$` in a compose command is eaten.** Docker compose replaces `$VAR` with
  nothing; our cleanup job once deleted nothing for that reason. Write `$$`.
- Applying a changed compose restarts the containers and kills work in progress.
- Quotas: we hit 16 vCPU (`ERR-04-003`), later 32 vCPU and 64 GB RAM. A rental
  counted against the memory quota and blocked CPU CVMs. Rehearse **before** you
  order the H200.
- The API refused a compose with a 45 KB base64 block ("violates our terms of
  use"). Put nothing of that kind in the compose; the manifests go in the env.
- With CLI 1.1.21, `logs` and `upgrade` returned 404 on GPU rentals. If 1.3.1 does
  the same, use the dashboard.
- vLLM was about 1.1x slower inside the TEE.

From reading the CLI and dstack:

- **Never use `--init-script docker_cleanup` or `--ephemeral-data-disk`.** They
  erase the volumes: the server's database and all keys.
- Do not close port 8090 with `phala port-policy`. Phala reads the logs and the
  attestation through it.
- Do not use `--dev` in production. It opens SSH, and lunar-verify refuses a dev
  image.
- An env value reaches a container only if the compose names it as `${NAME}`.

## Troubleshooting

| symptom | cause |
|---|---|
| `init` exits: missing variable | no default pre-launch script, or an incomplete env file |
| image pull fails | packages private and no `DSTACK_DOCKER_*` lines, or an image without linux/amd64 |
| `attest` unhealthy, `/v1/Attest` gives 404 | dstack OS older than 0.6.0 |
| the URL gives a TLS or 502 error | the `s` is missing after the port, or `edge` is not up yet |
| `indexer` health stays at 503 | the replay is still running, or the RPC provider does not serve `eth_call` at recent blocks or the log range; see its log |
| `serverd` refuses to start | the lease values in the compose do not add up to the manifest's settlement window (14705) |
| signer log shows `balance_below_required` | send Sepolia ETH to the signer |
| chat fails, everything else works | `vllm` is still loading, or this is a CPU rehearsal |
| lunar-verify fails on `compose-hash-pin` | the CVM runs another release than the one you pinned |

## What was tested

On 2026-12-18, without Phala and without Docker:

- The service commands of the compose ran as sandboxed processes on orbital-one
  (aarch64), against anvil with Sepolia's chain id and a fake dstack socket, in
  both endpoint modes. All origins but the chain RPC answered over SNI
  passthrough. serverd's path to keyd through `shim` and `edge` worked.
  lunar-verify passed its binding checks and ended with exit 3, since the quote
  was fake.
- The `rpc` relay was tested separately against a public Sepolia RPC. In the
  sandbox run nginx could not start, because it ran there as a fake root.
- `vault.sh` ran against anvil, not against Sepolia.
- hadolint, shellcheck, actionlint and `docker compose config` pass.

Not tested: building or running the images, linux/amd64, the GitHub workflow,
any `phala` command that needs an account, a real quote, the GPU, vLLM, Tor
publication from the CVM, and a paid chat through this compose. The rehearsal is
the first real test of most of these.
