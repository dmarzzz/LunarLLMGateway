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
| Ollama | `vllm` | gpt-oss-120b pinned by commit, served as `gpt-oss-120b`. It reasons before it answers, and the reasoning counts as output, so the answer limit is 4096 tokens |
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

- That their own client accepts only the CVM's CA. With a public CA left trusted,
  Phala's gateway could still read everything; see [Use it](#8-use-it).
- Intel TDX, NVIDIA confidential computing, and Phala's KMS, which holds the key
  of the CVM's disk.
- The code in the release: the compose text and the image digests are measured.
- **Who built the images. A VERIFIED result proves which image digests run, not
  what is inside them.** An operator could push an edge that copies prompts and
  publish its digest; every hash would match. Against that, the release workflow
  has GitHub sign where each of our six images was built, and
  [`verify-images.sh`](#check-the-images-operator-and-every-user) checks it. A
  user who skips that step trusts the operator's word. A user who runs it still
  trusts GitHub (its runners and its signing), the base images and third-party
  images that our files pin by digest, and their own reading of the source at
  the tag.
- Not measured: the values of the encrypted env. The operator knows the seeds,
  the management key and the challenge key, and chooses the RPC. By design, none
  of them gives access to prompts.
- **The operator's whole upgrade history for this app id, not only the release
  that runs now.** The CA key, the TLS key and the onion keys are on the CVM's
  disk and survive upgrades, and Phala's KMS derives the disk key from the app
  id, not from the compose. An operator can deploy a compose that copies these
  keys out and then deploy the published one again. Every hash matches again and
  lunar-verify says VERIFIED, while the operator can pose as the endpoint and
  read prompts. **A VERIFIED result does not exclude a key leak under an earlier
  compose, and verifying often does not either.** It proves which code runs now
  and which key that code uses, not that nobody else has the key.

We cannot close that last gap inside the compose. New keys on every boot, kept
only in memory, would not be enough: containers that an earlier compose left on
the same disk start again at the next boot and could read them. They would also
change the onion addresses, and with them the manifest that wallets pin. What
helps today:

- The operator publishes the `app-compose.json` of **every** deployment under the
  app id, rehearsals and debugging included, and never reuses an app id that ran
  anything else.
- If such a compose did run, or a key may have leaked, only a new CVM gives new
  keys. It has a new app id, so it needs a new manifest, and
  [a new vault](#upgrade).
- If the app uses Phala's onchain KMS, its `DstackApp` contract emits
  `ComposeHashAdded` for each compose that was ever allowed to boot. A user can
  compare these events with the published list. Without it, the list is the
  operator's word.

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
   **It must be public before the first tag:** GitHub signs image attestations for
   a private repository only on Enterprise Cloud, and the release fails without.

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
images, pushes them to GHCR, has GitHub sign an attestation for each digest, and
collects the digests.

The lint job also sends 3000 streams through the edge, and builds nothing if one
is cut short. `cmd/edge` once had that fault, in about 1 of 200 streamed replies
to a POST. The fix is an `EnableFullDuplex` call in `cmd/edge/main.go`; with it
all 3000 pass. If `edge streams whole responses` fails, the commit lacks the fix
or the fault is back: repair `cmd/edge`, do not skip the step.

A tag holds the commit, not the edits in your checkout, and `scripts/ob` tests the
checkout. So the first line refuses any file that is not committed. Tag only if
the block ends with `ready to tag`:

```sh
test -z "$(git status --porcelain)" &&
  git grep -n EnableFullDuplex HEAD -- cmd/edge/main.go &&
  scripts/ob 'go vet ./... && go test -count=3000 -failfast -run "^TestSSEFlush$" ./cmd/edge' &&
  echo "ready to tag"
```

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

Check the attestations as a user would, before you deploy:

```sh
git checkout v0.1.0
deploy/phala/verify-images.sh v0.1.0 "$(find run/phala/release -name images.env)"
```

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
**dstack OS 0.6.0**. On 0.5.x it gets a 404 and falls back to `/GetQuote` and
`/Info`; the evidence then holds a quote, its event log and the VM config, and
lunar-verify sends dstack's verifier that form. The fallback is tested against
fakes only, not on a 0.5.x machine. Choose an image and keep its
`os_image_hash`; users pin it.

```sh
phala os-images --prod
phala os-images --prod --json | jq '.. | objects | select(.os_image_hash?) | {name, os_image_hash}'
phala instance-types cpu
```

```sh
phala deploy -n lunar-rehearsal \
  -c run/phala/compose.cpu.yml -e run/phala/secrets/phala.env \
  -t tdx.medium --disk-size 40G --image IMAGE_NAME \
  --public-logs --no-public-sysinfo --listed --wait
```

- **`--public-logs` is for CVMs that never serve a user.** With it, `phala logs` can read
  the containers, and so can anyone who knows the app id. Without it the CLI
  refuses (`ERR-17-006`, "Container logs are disabled") and the guest agent does
  not serve logs at all, to you either. Our services log no secrets on purpose,
  but an RPC error can show the RPC URL: put a provider key in `phala.env` that
  you can revoke. After the rehearsal revoke it, and put a new one in `phala.env`
  before you go to production.
- Leave the TCB info public: users and the Trust Center need it.
- `--listed` puts the app on the Trust Center.
- The CLI encrypts the env file on your machine for the CVM's key.
- Keep Phala's default pre-launch script. It sets `DSTACK_APP_ID` and
  `DSTACK_GATEWAY_DOMAIN`, without which `init` refuses to start.

Continue with [Check](#6-check), including its part on logs, and
[Verify](#7-verify). Do not go on before every container is healthy or explained:
in production you cannot read why one is not. Then
[delete the CVM](#10-teardown). The production CVM has another app id, so the
manifest and all URLs change. That is harmless while nobody has deposited.

## 5. Production on an H200 ($)

### Order the machine

In September our account could not order an H200 through the API or the CLI, so
use the dashboard: cloud.phala.com, GPU TEE, Start Building, Custom Configuration.

- 1x H200: 24 vCPU, 192 GB RAM, 141 GB VRAM, 1 TB disk.
- On-demand is enough for a test. A commitment is paid upfront for the full term.
- If the form offers an OS image, take 0.6.0 or newer. Our September rental ran
  0.5.9, and on 2026-12-20 the newest production GPU image in `phala os-images`
  was `dstack-nvidia-0.5.15`. On 0.5.x `attest` uses its fallback.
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

`--no-public-logs` must be there, since the CLI's default is public. The logs
hold no prompts, but they show when requests come in, and on a public port.

The first boot pulls the vLLM image and 65 GB of weights. Until that is done,
everything but chat works.

## 6. Check

```sh
export CVM=THE_UUID
phala ps "$CVM"
```

This is the main check in production, where nobody can read container logs, so
the health checks say what the logs would. Container names are
`dstack-<service>-1`, and the STATUS column must show:

| container | expected status | what it proves |
|---|---|---|
| `init`, `db-init` | `Exited (0)` | keys and config made; the database belongs to this vault |
| `indexer` | `(healthy)`, up to 15 minutes | the replay from the deploy block matches the vault |
| `signer` | `(healthy)` | it can sign: at least 0.6 ETH, and the base fee is below its cap |
| `challenger` | `(healthy)`, up to 5 minutes | deployment verified, the vault's events scanned, no critical alarm |
| `attest` | `(healthy)` | the guest agent gives a quote |
| `vllm` | `(healthy)`, up to 30 minutes | the model is loaded |
| `shim` | `Up` | it has no health check |
| the rest | `(healthy)` | the service answers |

**`challenger` and `signer` must both say `(healthy)`, not `(health: starting)`,
before you publish the manifest or anyone deposits.** Without them, a user can
exit with an old, higher balance. If `phala ps` does not list containers, the
same table is on the guest agent's page, `https://<app-id>-8090.<gateway>/`.

Check the signer's money on chain as well:

```sh
RPC=https://ethereum-sepolia-rpc.publicnode.com
cast balance --ether SIGNER_ADDRESS --rpc-url "$RPC"     # at least 0.6
cast base-fee --rpc-url "$RPC"                           # well below 50000000000
```

The serial console works in production too. It has the boot and the output of
`docker compose up`, so it names the container that stopped a boot, for example
`service "init" didn't complete successfully: exit 1`. It does **not** have what
the container itself printed:

```sh
phala logs --serial --cvm-id "$CVM" -n 100
```

### Container logs (never in production)

On a rehearsal or debugging CVM, with `--public-logs`, you can also read the
reasons:

```sh
phala logs dstack-init-1 --cvm-id "$CVM" -n 50
phala logs dstack-challenger-1 --cvm-id "$CVM" -n 50     # deployment verified
phala logs dstack-signer-1 --cvm-id "$CVM" -n 50         # "warnings":[]
```

**Never use `--public-logs` on a CVM that has served a user or whose manifest is
published**, not even for a minute. The logs of containers that were already there
become public too, up to 30 MB for each. keyd writes a line for every chat: time,
key-hash prefix, model, exact request and response sizes, and cost. Someone who
also sees a client's network traffic can match times and sizes to a person, which
undoes the privacy that users came for. Switching back to `--no-public-logs` does
not recall what was copied.

### Debug a production failure

Leave production as it is, with its logs off, and repeat the failure on a fresh
CVM that no user knows:

1. Make an RPC provider key for this run only.
2. Put the production files aside, **on the Mac and on orbital-one**. Nothing below
   may overwrite the seeds or the manifest:

   ```sh
   test ! -e run/phala.production && mv run/phala run/phala.production
   OB_NOSYNC=1 scripts/ob 'test ! -e run/phala.production && mv run/phala run/phala.production'
   ```

3. Make a separate vault as in [Vault](#2-vault), with the throwaway key as
   `ZKAPI_RPC_URL` in `deployer.env` and another `DEPLOYMENT_ID`. Never reuse
   production's `phala.env`: two signers would fight over nonces, and two servers
   would accept the same note. The new signer needs its 0.6 Sepolia ETH only if
   the fault is in `signer` or `challenger`.

   ```sh
   scripts/ob 'DEPLOYMENT_ID=lunar-phala-debug nohup bash deploy/phala/vault.sh > run/phala-vault.log 2>&1 < /dev/null &'
   ```

4. Render the compose from the same tag and the same `images.env` as production,
   with `--cpu` if the fault is not in `vllm`:

   ```sh
   deploy/phala/render.sh --cpu "$(find run/phala.production/release -name images.env)"
   ```

5. Deploy it as a new CVM and read its logs as above. Send only test prompts, and
   give its URLs and its manifest to nobody:

   ```sh
   phala deploy -n lunar-debug \
     -c run/phala/compose.cpu.yml -e run/phala/secrets/phala.env \
     -t tdx.medium --disk-size 40G --image IMAGE_NAME \
     --public-logs --no-public-sysinfo --no-listed --wait
   ```

6. [Delete that CVM](#10-teardown), **revoke the throwaway RPC key**, and put the
   production files back:

   ```sh
   mv run/phala "run/phala.debug.$(date +%s)" && mv run/phala.production run/phala
   OB_NOSYNC=1 scripts/ob 'mv run/phala "run/phala.debug.$(date +%s)" && mv run/phala.production run/phala'
   ```

Ship the repair to production as a normal [upgrade](#upgrade).

A fault in `vllm` needs a GPU, so this means a second rental ($132). The one
exception is a new rental whose manifest is not published and which has served
nobody but you: deploy there with `--public-logs`, read, then deploy again with
`--no-public-logs`. After that revoke the RPC key that was in `phala.env`,
[set a new one](#change-the-encrypted-env), and publish both `app-compose.json`
files. Once the manifest is out, the exception is over. If a fault shows only with
production's own database, the states in `phala ps` and the serial console are all
there is.

### From outside

With the app id and gateway domain that `phala cvms get` shows:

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

# The onion addresses (rpc, server, keyd) are names in the TLS certificate:
openssl s_client -connect "$H:443" -servername "$H" </dev/null 2>/dev/null \
  | openssl x509 -noout -ext subjectAltName | tr ',' '\n' | grep onion
```

Until [Verify](#7-verify) passes, this CA is only what the network gave you.

On the GPU machine, also check that the GPU is in confidential mode.
`nvidia-smi conf-compute -q` must report `CC State: ON`, but production images
have no shell, so ask Phala for the NVIDIA attestation of the rental.
lunar-verify covers the CPU side (TDX) only.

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
compare with `compose.cpu.yml`. Read the other fields too. `pre_launch_script`
runs inside the CVM and is measured like the compose, `allowed_envs` must hold
only names from `deploy/phala/env.example`, and `public_logs` must be `false` in
production.

Attach `app-compose.json`, `images.env` and the OS image hash to the GitHub
release. Publish the hash from step 4, not one copied from the running CVM. Keep
the files of all earlier deployments of this app id published: users have to
trust [all of them](#what-a-user-has-to-trust).

### Trust Center

Open `https://trust.phala.com/app/<app-id>`. It checks the quote, the OS and the
compose hash. It does not know our manifest or TLS key, which is why
lunar-verify exists.

### Check the images (operator and every user)

lunar-verify compares digests. This step shows that the digests are our source.
It needs `images.env` from the release, git, and the `gh` CLI, logged in to any
GitHub account:

```sh
git clone https://github.com/dmarzzz/LunarLLMGateway && cd LunarLLMGateway
git checkout v0.1.0
mkdir -p run/phala          # put images.env and app-compose.json here
deploy/phala/verify-images.sh v0.1.0 run/phala/images.env
deploy/phala/render.sh run/phala/images.env
jq -r .docker_compose_file run/phala/app-compose.json | diff - run/phala/compose.yml
```

`verify-images.sh` must end with `all 6 images were built from v0.1.0`. For each
digest it checks that GitHub signed it for this repository, for `images.yml`, for
the tag, and for the commit that you have checked out, on a runner of GitHub's.
It exits with 1 at the first image that fails. The diff must be empty, apart from
blank lines at the end: it ties these digests to the compose that lunar-verify
pins. **Without both, the operator's word is all that says what the images do.**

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
| 0 | verified: the quote, the code that runs now, the OS, the manifest and the TLS key. Your client must still be [limited to that key's CA](#trust-the-cvms-ca-and-no-other). It does not exclude that an earlier compose [leaked the key](#what-a-user-has-to-trust) |
| 1 | a check failed. Do not send prompts |
| 2 | wrong usage |
| 3 | consistent but **not verified**: no verifier, or a hash was not pinned |

If only the TCB status fails, read the advisories before you use
`--allow-tcb-status`. Exit 0 says nothing about what is inside the images: that
the pinned compose is our source is shown only by
[Check the images](#check-the-images-operator-and-every-user).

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

Clients use our `zkapi-clientd` and an unmodified lunarproxy, as `scripts/e2e.sh`
does (`scripts/e2e-tor.sh` in onion mode), with one difference: here the client
must also stop trusting public CAs.

### Trust the CVM's CA and no other

lunar-verify shows that the key behind `ca.crt` is in the CVM. That protects
nobody whose client also accepts other CAs. Phala's gateway holds a publicly
trusted wildcard certificate for `*.<gateway>`, which covers our hostnames. With
it, the gateway could end TLS itself, after a VERIFIED result, and read the
prompts and the inference key.

**Linux.** Use [`clientd.sh`](../deploy/phala/clientd.sh) from this repository in
place of the `zkapi-clientd` binary. The lunarproxy `--env-file`, with absolute
paths and no quotes:

```
ZKAPI_DEPLOYMENT_MANIFEST=/path/to/manifest.json
LUNAR_CLIENTD=/path/to/zkapi-clientd
SSL_CERT_FILE=/path/to/ca.crt
SSL_CERT_DIR=/nonexistent
```

```sh
lunarproxy config --zkapi-bin "$PWD/deploy/phala/clientd.sh" --env-file /path/to/client.env
```

Run `zkapi-clientd` by hand, for setup or a withdrawal, through the script too:

```sh
(set -a; . /path/to/client.env; exec deploy/phala/clientd.sh --config-dir PROFILE withdraw)
```

Why it takes all three:

- `SSL_CERT_FILE` alone adds our CA. Go still reads the public ones from
  `/etc/ssl/certs`.
- `SSL_CERT_DIR` must therefore be set too, to a directory that does not exist.
  This is enough for `zkapi-clientd`, which is Go.
- It is **not** enough for `zkapi-walletd`, the wallet process that clientd
  starts and that receives the inference key. Its TLS library adds the system
  directories whatever the variables say. `clientd.sh` hides those directories
  from both programs, sets `SSL_CERT_DIR` itself, and starts nothing if it cannot.

The script needs util-linux and a system that lets users make private mounts.
Ubuntu 24.04 does not by default. Run the client in a container without public
CAs there, or allow it with `sysctl kernel.apparmor_restrict_unprivileged_userns=0`,
which loosens a protection of the whole machine.

**Check it before the first prompt.** A public https site must be refused. Use
the same two kinds of program, here from the repository root:

```sh
go build -o run/bin/lunar-verify ./cmd/lunar-verify
set -a; . /path/to/client.env; set +a
walletd=$(dirname "$LUNAR_CLIENTD")/zkapi-walletd
public() { "$@" client --deployment https://example.com/ --listen 127.0.0.1:0 \
  --state-dir "$(mktemp -d)" --proof-setup-dir /path/to/proof-setup; }

public "$walletd"                                             # control: accepts it
LUNAR_CLIENTD=$walletd public deploy/phala/clientd.sh         # must refuse it
LUNAR_CLIENTD=$PWD/run/bin/lunar-verify deploy/phala/clientd.sh \
  --url https://example.com --manifest "$ZKAPI_DEPLOYMENT_MANIFEST"   # must refuse it
```

| command | expected |
|---|---|
| control | `invalid deployment manifest https://example.com/`: the page arrived, so the certificate was accepted |
| companion in `clientd.sh` | `failed to fetch deployment manifest` |
| Go in `clientd.sh` | `x509: certificate signed by unknown authority` |

If the control also says `failed to fetch`, the machine has no network and the
check shows nothing. If one of the other two gets through, do not send prompts.

**macOS.** Do not use tls mode from a Mac. Go ignores both variables there and
asks the system, which trusts every public CA. Adding `ca.crt` to the keychain
makes the client work but leaves the same hole, and it also lets whoever has that
CA key pose as any website to your Mac. Run the client in a Linux VM as above, or
use onion mode, also in a Linux VM, because clientd checks our certificate there
too. A native Mac client needs an SPKI pin in clientd, or a certificate from a
public CA on a domain that the gateway holds no certificate for. Neither exists
today.

**Onion mode.** The onion address authenticates the CVM and Phala's gateway is
not in the path, so a public certificate gives nobody access. `SSL_CERT_FILE` is
still needed, and the same setup works.

The wallet pays in Sepolia ETH. Make one deposit, one chat and one withdrawal
yourself before you give the manifest to anyone else.

## 9. Operate

### Watch

Daily: `phala ps`, with the table in [Check](#6-check). `challenger` is unhealthy
on a critical alarm, such as a missed or urgent challenge, stale polls or no new
block for 10 minutes. `signer` is unhealthy when its balance or fee cap would not
cover a challenge. Container logs are off in production, so these two states are
the alarm: put the command in a cron job. It prints every container that is
neither healthy nor a finished one-shot, and nothing when all is well:

```sh
phala ps "$CVM" --json | jq -rn '[inputs.containers[]?]
  | if length == 0 then "no containers listed: CVM down?" else .[]
    | select(.status | test("\\(healthy\\)|^Exited \\(0\\)") | not)
    | select((.names[0] | test("shim")) and (.status | startswith("Up")) | not)
    | "\(.names[0]) \(.status)" end'
```

Also check the signer's balance (0.6 Sepolia ETH), the balance of the Phala
account in the dashboard, and the disk, which `--no-public-sysinfo` hides from the
guest agent's page:

```sh
cast balance --ether SIGNER_ADDRESS --rpc-url https://ethereum-sepolia-rpc.publicnode.com
phala cvms get "$CVM"
```

### Upgrade

Tag, download and render as in [Release](#1-release), then:

```sh
phala deploy --cvm-id "$CVM" -c run/phala/compose.yml -e run/phala/secrets/phala.env \
  --no-public-logs --no-public-sysinfo --listed --prepare-only
phala deploy --cvm-id "$CVM" -c run/phala/compose.yml -e run/phala/secrets/phala.env \
  --no-public-logs --no-public-sysinfo --listed --wait
```

`--prepare-only` changes nothing and prints the new compose hash. The update
restarts the containers and ends requests in flight; chat is down until vLLM has
loaded the model again. The app id, volumes, keys and manifest stay, so wallets
go on working. Wait until `phala ps` shows `challenger` and `signer` healthy, then
publish the new `app-compose.json`: until you do, lunar-verify fails for users, as
it should. Leave the old ones published.

To roll back, deploy the previous release's compose in the same way. Never move
to another vault in place: `db-init` refuses a database of another vault. A new
vault gets a new CVM.

### Change the encrypted env

```sh
$EDITOR run/phala/secrets/phala.env
phala envs update "$CVM" -e run/phala/secrets/phala.env
```

This replaces the whole set, so always pass the complete file. The compose hash
does not change. Afterwards check `challenger` and `signer` in `phala ps` as after
an upgrade.

| value | can it change? |
|---|---|
| `ZKAPI_RPC_URL`, `PUBLIC_RPC_URL`, `KEYD_MANAGEMENT_KEY` | yes |
| `ZKAPI_CHALLENGE_PRIVATE_KEY` and `_SENDER` | yes, together; see [below](#change-the-signer-account) |
| `ZKAPI_STATE_SEED`, `ZKAPI_CLEAR_SEED` | never; the vault has their public keys |
| `LUNAR_MANIFEST_B64`, `LUNAR_TRUSTED_B64` | never after the first deposit |

### Change the signer account

1. Make a new account (`cast wallet new`) and send it 0.6 Sepolia ETH.
2. Put its key and address in `phala.env`, both, and run `phala envs update` as
   above.
3. Wait until `phala ps` shows `challenger` and `signer` as `(healthy)`.

The challenger's checkpoint belongs to one account. `zkapi-run` sees the new
`_SENDER`, keeps the old checkpoint on the disk as `challenges.json.<old address>`
and starts a new one, which scans the vault from its deploy block. If you go back
to the old account, its checkpoint comes back too, with the nonces it reserved.

For a planned change, wait until no challenge is pending. After a leak, change the
account at once: the new scan finds open escapes again. Then move the money out of
the old account. A thief can spend its ETH, but the key gives no access to the
vault or to prompts.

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

From testing the client:

- **`SSL_CERT_FILE` and `SSL_CERT_DIR` together do not switch off public CAs in
  `zkapi-walletd`.** Use [`clientd.sh`](#trust-the-cvms-ca-and-no-other).

From reading the CLI and dstack:

- **Never use `--init-script docker_cleanup` or `--ephemeral-data-disk`.** They
  erase the volumes: the server's database and all keys.
- Do not close port 8090 with `phala port-policy`. Phala reads the logs and the
  attestation through it.
- Do not use `--dev` in production. It opens SSH, and lunar-verify refuses a dev
  image.
- An env value reaches a container only if the compose names it as `${NAME}`.

## Troubleshooting

In production you see the status in `phala ps`, the serial console and the public
URLs. For the text of a container's log, see
[Debug a production failure](#debug-a-production-failure).

| symptom | cause |
|---|---|
| `phala logs dstack-...` fails with `ERR-17-006` | the CVM runs with `--no-public-logs`, as production must. Do not switch it on: [debug on a fresh CVM](#debug-a-production-failure) |
| `init` did not exit with 0 | no default pre-launch script, an incomplete env file, or a value that is not what its name says; init refuses odd characters and second lines |
| `db-init` did not exit with 0 | the disk has a database of another vault |
| `rpc` restarts | `PUBLIC_RPC_URL` is not a plain https URL |
| image pull fails | packages private and no `DSTACK_DOCKER_*` lines, or an image without linux/amd64 |
| `attest` unhealthy on dstack OS 0.5.x | the fallback to `/GetQuote` and `/Info` failed: read the error of `/attestation` on a CVM with public logs |
| the URL gives a TLS or 502 error | the `s` is missing after the port, or `edge` is not up yet |
| `indexer` stays unhealthy, `/health` gives 503 | the replay is still running, or the RPC provider does not serve `eth_call` at recent blocks or the log range. Try that provider in the rehearsal, where the log shows it |
| `serverd` restarts | the lease values in the compose do not add up to the manifest's settlement window (14705) |
| `signer` unhealthy | balance below 0.6 Sepolia ETH, base fee near the 50 gwei cap, or the RPC does not answer: check with the two `cast` commands in [Check](#6-check) |
| `challenger` restarts right after an env change | `_SENDER` is not an address, or the manifest values now name another deploy block; restore them. A new signer account alone is no cause |
| `verify-images.sh` fails | an image without our attestation: do not deploy it, do not use it. Or `gh` is not logged in, or the checkout is not at the tag |
| `challenger` unhealthy, `signer` healthy | `indexer` is not healthy, the RPC is behind, or a challenge is due and blocked. Look at the signer address in a block explorer, and treat it as urgent when users have deposited |
| chat fails, everything else works | `vllm` is still loading, or this is a CPU rehearsal |
| `[clientd.sh] error: this system refuses private mounts` | Ubuntu 24.04 or a container without user namespaces; see [Use it](#trust-the-cvms-ca-and-no-other). Do not go back to the bare binary |
| lunar-verify fails on `compose-hash-pin` | the CVM runs another release than the one you pinned |

## What was tested

On 2026-12-18, without Phala and without Docker:

- `deploy/docker/test.sh` passes on orbital-one, under dash and busybox. It covers
  hostile env values, `db-init` with the real `zkapi` while its lock is held, a
  change of the signer account with the real `zkapi-challenged` up to its first
  RPC call, `verify-images.sh` against a fake `gh`, and the health checks of
  `challenger` and `signer` against fake replies. It also runs `clientd.sh`: the
  real `zkapi-walletd` accepts https://example.com with both variables set, and
  refuses it under the script. `zkapi-clientd` itself has not run under it yet.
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

Not tested: building or running the images, linux/amd64, the GitHub workflow and
its attestations, a change of the signer account with a challenge pending,
any `phala` command that needs an account, a real quote, the GPU, vLLM, Tor
publication from the CVM, and a paid chat through this compose. The rehearsal is
the first real test of most of these.
