# Running the gateway on Phala

Run one gateway per vault on Sepolia. **Use test ETH only.** The CPU
rehearsal checks deployment and attestation without inference. The GPU
version adds a local vLLM server. Both machines incur charges.

1. [Prepare a signed release](#1-release) from a clean Linux checkout.
2. [Create your vault](#2-vault) and fund the challenge signer.
3. [Choose the paid route](#3-choose-tls-or-onion), rehearse on CPU,
   then [attach to an H200](#attach-the-stack).
4. [Check the services](#6-check), [verify the deployment](#7-verify)
   and [test a paid chat](#8-use-it) before inviting users.

Use [RC4](https://github.com/dmarzzz/LunarLLMGateway/releases/tag/v0.1.0-rc4)
or a newer reviewed build. RC3 predates the split between private key
management and public inference.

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
| serverd | `serverd` | manages keys at `http://keyd:18722` and advertises the manifest’s public inference URL |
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

Use Linux with the [build tools](BUILD.md#box-toolchain) plus the GitHub CLI
(`gh auth login`). You can skip Tor, Anvil and a local model for this path.
Docker Compose adds a local syntax check. Keep the working directory private.
The ignored `run/` directory will contain wallet keys.

You need a Phala Cloud account with credit, a Sepolia RPC, a funded Sepolia
deployer and a vault owner address. Keep the owner's key offline.

```sh
phala() { npx -y phala@1.3.1 "$@"; }
phala login
phala status
```

## 1. Release

Choose a tag that includes `deploy/phala/prepare.sh`. For your own build,
fork the repository, enable Actions, then push a fresh version tag on your
fork at the commit you reviewed. For example, use `git tag v0.1.0` followed
by `git push origin v0.1.0` on a fork without that tag. Check that the `images` workflow succeeded
and the six `lunar-*` GHCR packages are public. Your fork must be able to
issue GitHub artifact attestations. The pinned zkAPI commit must be fetchable.

Run the following from the directory where you want your checkout. Use the
repository and tag you trust. `LUNAR_REPO` selects both the package owner
and the trusted workflow, so keep it set through verification.

```sh
export LUNAR_REPO=YOUR_ORG/LunarLLMGateway
export TAG=YOUR_TAG
git clone --branch "$TAG" --recurse-submodules "https://github.com/$LUNAR_REPO.git" gateway
cd gateway
deploy/phala/prepare.sh "$TAG"
```

This downloads the tag's release artifact, checks the origin of all six
images, regenerates both Compose files and compares them byte for byte.
Stop if any step fails. Only deploy the files in `run/phala/`.

## 2. Vault

In the same checkout, create a private file. Use a fresh deployer with
Sepolia funds and a separate RPC URL from the public relay. The script
reads this as shell input. Never use a file provided by another operator.

```sh
umask 077
mkdir -p run/phala/secrets
"${EDITOR:-vi}" run/phala/secrets/deployer.env
```

```
DEPLOYER_PRIVATE_KEY=0x...
ZKAPI_RPC_URL=https://...
OWNER=0x...
TREASURY=0x...
```

**The next command spends Sepolia ETH.** It builds the signing tool,
broadcasts once and waits for 64 confirmations.

```sh
bash deploy/phala/vault.sh
```

Send at least **0.6 Sepolia ETH** to the signer address printed at the end.
Keep the resulting `run/phala/secrets/phala.env` private. Back up the seeds
offline. The vault's signing keys are permanent. Remove the deployer key
from this host once finalization succeeds.

If a broadcast fails, check `run/phala/logs/deploy.log` and the receipts in
`run/phala/broadcast/`. Confirm which transactions landed before retrying.
Never erase a broadcast to force another deployment.

**Run only one CVM per vault at a time.** Independent databases can accept
the same note twice. Delete the rehearsal before starting the GPU machine.
Never take deposits on a disposable rehearsal. Use a fresh checkout and a
unique `DEPLOYMENT_ID` for each vault on RC4. If `vault.sh --help` lists
`LUNAR_PHALA_OUT`, you can use separate directories in one checkout. Give
each its own `secrets/deployer.env` and use the printed path to `phala.env`.

## 3. Choose tls or onion

`LUNAR_ENDPOINTS` in the compose decides which URLs the manifest names:

- `tls` (default): the four passthrough URLs.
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
  --no-dev-os --no-public-logs --no-public-sysinfo --listed --wait
```

- Leave logs private. Only [debug](#container-logs-never-in-production) on a
  disposable vault with separate credentials. An RPC error can reveal the URL.
- Leave the TCB info public: users and the Trust Center need it.
- `--listed` puts the app on the Trust Center.
- The CLI encrypts the env file on your machine for the CVM's key.
- Keep Phala's default pre-launch script. It sets `DSTACK_APP_ID` and
  `DSTACK_GATEWAY_DOMAIN`, without which `init` refuses to start.

Continue with [Check](#6-check) and
[Verify](#7-verify). Do not go on before every container is healthy or explained:
in production you cannot read why one is not. Then
[delete the CVM](#10-teardown). The production CVM has another app id, so the
manifest and all URLs change. That is harmless while nobody has deposited.

## 5. Production on an H200 ($)

### Order the machine

Check the live price, billing minimum and availability in the Phala dashboard
before ordering. Choose GPU TEE, H200, a stock template and SSH off.
Attach your Compose file after the machine is ready.

- 1x H200: 24 vCPU, 192 GB RAM, 141 GB VRAM, 1 TB disk.
- On-demand is enough for a test. A commitment is paid upfront for the full term.
- Prefer dstack OS 0.6 or newer when offered. Record the exact image hash.
- Check the auto-renew setting and budget for provisioning time.
- **Put the whole rental in the balance before ordering.** The first 24 hours
  are charged at the order, every later hour from the balance. At the $5.50 an
  hour of December 2026 that is $132 a day: $264 for two days, $396 for three.
- **At a balance of zero Phala suspends the workspace and destroys the GPU
  machine.** A CPU CVM is stopped and its disk kept for 30 days. A GPU rental is
  released within two minutes: its disk, the keys made on it and its app id are
  gone, and a later top-up does not bring them back. See
  [When the balance runs out](#when-the-balance-runs-out).
- An order cannot be placed from the CLI. `phala deploy -t h200.small` answers
  `No teepod found matching all requirements` and points to the dashboard.

### Attach the stack

```sh
phala cvms list
export CVM=THE_UUID
phala cvms get "$CVM" --json | jq '{domain:.gateway.base_domain, os:.os.os_image_hash, compose_hash}'
phala deploy --cvm-id "$CVM" \
  -c run/phala/compose.yml -e run/phala/secrets/phala.env \
  --no-dev-os --no-public-logs --no-public-sysinfo --listed --wait
```

Without `--no-dev-os`, an update can keep SSH access and rewrite your local
Compose file. Keep logs private and [verify the measured Compose file](#7-verify)
before accepting traffic. A new deployment cannot undo earlier key exposure.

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
| `keyd` | `(healthy)` | the upstream lists every enabled model (CPU rehearsal checks process liveness only) |
| `serverd` | `(healthy)` | the vault root service reports `ok` |
| the rest | `(healthy)` | the service answers |

**Wait until both `challenger` and `signer` are healthy before publishing the
manifest or accepting deposits.** Without them, a user can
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

Use serial output and health checks first. Reproduce failures on a separate
CPU rehearsal with a separate vault and throwaway credentials. Never enable
public logs on a machine that serves users.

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
  | openssl x509 -noout -text | tr ',' '\n' | grep onion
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
jq -ej .docker_compose_file run/phala/app-compose.json | cmp - run/phala/compose.yml
```

Require a byte-for-byte match. For a CPU rehearsal, compare with
`compose.cpu.yml`. Review `pre_launch_script` too. It runs inside the CVM.
Check that `allowed_envs` contains only names from `deploy/phala/env.example`
and `public_logs` is `false`.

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
# Set LUNAR_REPO and TAG to the reviewed release as in section 1.
git clone --branch "$TAG" "https://github.com/$LUNAR_REPO.git" gateway
cd gateway
mkdir -p run/phala          # put images.env and app-compose.json here
deploy/phala/verify-images.sh "$TAG" run/phala/images.env
deploy/phala/render.sh run/phala/images.env
jq -ej .docker_compose_file run/phala/app-compose.json | cmp - run/phala/compose.yml
```

`verify-images.sh` must end with `all 6 images were built from <your tag>`. For each
digest it checks that GitHub signed it for this repository, for `images.yml`, for
the tag, and for the commit that you have checked out, on a runner of GitHub's.
Require a byte-for-byte match with the Compose file that lunar-verify pins.
**Without both, the operator's word is all that says what the images do.**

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

Follow the [client guide](USING.md) for the Phala profile. Before funding
or chatting, complete section 7 and the CA checks below. Make a deposit,
a streamed chat with usage and a withdrawal yourself before handing out
the manifest.

### Encrypted chat in RC5

Run the pinned verification command above with `--print-lunar-key`. Only use
stdout after a zero exit. The extra query `lunar_key=1` binds the SHA-256
of keyd's raw 32-byte public key into the fresh CPU quote. The flag prints
the verified hex key and sends diagnostics to stderr. Distribute this pin
independently of the relay. Every keyd restart requires a new verification
and a new pin. Old links must fail closed.

For non-streaming text, send one user message containing `lunar-v1:` followed
by standard padded base64 of a fresh NaCl box public key (32 bytes), nonce
(24 bytes) and authenticated box. Use a new client key pair for each request.
Encrypt UTF-8 JSON with `model`, `messages` and `expires` (Unix seconds, up to
four minutes ahead). Pad with spaces to a multiple of 1024 bytes. The outer
model must match. The gateway accepts up to nine alternating text turns and
caps output at 2048 tokens or the model limit. It meters the decrypted request.
The assistant content has the same prefix and encoding, with just a fresh
nonce and box. Open it with the pinned gateway key and the request's secret
key. It contains `text`, `input`, `output`, `truncated` or a length error.
Discard the client key. Reject invalid responses without retrying in plaintext.

The ordinary OpenAI route still accepts plain requests. Encrypted clients
must never send those. Timing, approximate sizes and payment activity remain
visible. Trust in the client code and pin delivery, the deployment history,
the GPU and the model still matters. A compromised page can read input before
encryption. The CPU verifier does not establish those properties.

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
If your host refuses the mount, use a compatible Linux VM or an isolated
client container without public CAs.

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
    | "\(.names[0]) \(.status)" end'
```

Also check the signer's balance (0.6 Sepolia ETH), the balance of the Phala
account in the dashboard, and the disk, which `--no-public-sysinfo` hides from the
guest agent's page:

```sh
cast balance --ether SIGNER_ADDRESS --rpc-url https://ethereum-sepolia-rpc.publicnode.com
phala cvms get "$CVM"
```

### When the balance runs out

Phala sends two mails to the account's address, about a minute apart:
`Workspace suspended` and `GPU Instance Destroyed`. We got no earlier warning,
so make sure somebody reads that mailbox, and watch the balance yourself.

The key that `phala login` stores cannot read the balance. It can read whether
the workspace is suspended, which is enough for an alarm after the fact:

```sh
phala api /workspaces | jq -r '.data[0] | .billing_status, .suspended_at'
```

For a warning before the fact, the balance call asks for an API key with the
`usage:read` scope. Not tested here: our key has no such scope and is refused
with `ERR-06-016`.

```sh
phala --api-token "$USAGE_KEY" api /billing/balance
```

After a destroyed rental nothing of the machine is left to resume:

- The endpoint, the CA, the onion addresses and the app id are gone. A new order
  gets new ones, so the manifest and every published hash and URL change.
- The settlement database is gone with the disk. Do not point a new machine at
  the old vault: it would accept notes that the old machine had already seen.
  Use a new vault, as for any [new CVM](#upgrade).
- Users can no longer withdraw through the server. Whether a deposit can leave
  the old vault without one is not tested here.
- The challenge signer's key is in your env file, not on the machine. Move its
  ETH to the signer of the new vault.
- Mark the old endpoint and deposit address as dead wherever you published
  them, so that nobody deposits into a vault without a server.

### Upgrade

Use [Release](#1-release) to prepare the new images. Keep the same secrets,
volumes and client manifest. If upgrading from a build with public key
management or a separate verifier port, this changes issuer identity and
manifest bytes. Finish user withdrawals and settlement on the old deployment
first. Use a fresh vault and CVM for the new release. Never override the
issuer check. For later compatible upgrades, run the following commands.

```sh
phala deploy --cvm-id "$CVM" -c run/phala/compose.yml -e run/phala/secrets/phala.env \
  --no-dev-os --no-public-logs --no-public-sysinfo --listed --prepare-only
phala deploy --cvm-id "$CVM" -c run/phala/compose.yml -e run/phala/secrets/phala.env \
  --no-dev-os --no-public-logs --no-public-sysinfo --listed --wait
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

## Operating limits

Check current prices and rental terms before reserving hardware. Set a
teardown reminder. Keep the disk and named volumes through upgrades.
Never enable `--ephemeral-data-disk`, `--init-script docker_cleanup` or
`--dev`. Keep port 8090 available for Phala's attestation service. When
editing an inline Compose script, escape a literal dollar sign as `$$`.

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
| every URL resets the connection, and `phala cvms get` gives 404 | the balance ran out and Phala destroyed the rental: [When the balance runs out](#when-the-balance-runs-out) |
| `phala deploy -t h200.small` gives `No teepod found` | GPU machines are ordered in the dashboard, then attached with `--cvm-id` |

## What was tested

The RC3 CPU rehearsal on dstack 0.6.7 returned a verified CPU quote with
the Compose and OS pins, and the TLS and Tor routes answered. That run
predates this change to key management and the service layout. Repeat the
rehearsal with the new release before attaching a GPU.

`bash deploy/docker/test.sh` checks service commands with stubs, including
the private management URL, public inference URL, fork release selection,
image verification, rejection of altered Compose files and log settings.
`bash scripts/check.sh` runs the Go tests. These checks do not establish
a successful hardware boot, GPU attestation or a paid Sepolia conversation.
