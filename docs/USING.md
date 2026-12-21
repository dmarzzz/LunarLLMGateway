# Using the gateway

**Test money only. Never send real ETH.** The dev proving setup can put all
deposits at risk. Both clients call the network `mainnet`. The manifest selects
the actual chain. Check it before funding.

| Choose one route | Chain ID | Model | Who sees what |
|---|---:|---|---|
| Prototype over Tor | 31337 (Anvil) | `qwen2.5:7b` | The operator can read prompts. Mock verification checks identity only. |
| Phala over direct TLS | 11155111 (Sepolia) | `gpt-oss-120b` | Phala's gateway sees your IP. The GPU needs separate verification. |

Use a fresh Linux account or VM with Bash, git, Go 1.26+, rustup, a C compiler,
pkg-config, OpenSSL development headers, curl, jq and Python 3. Leave local ports
8790–8792 free. Use a separate wallet and directory for each deployment.
Stop on any error.

## 1. Build the client

Set the repository and tag to the release you reviewed. Its submodule pins
the wallet and client to the same zkAPI revision as the gateway.

```sh
export LUNAR_REPO=YOUR_ORG/LunarLLMGateway
export TAG=YOUR_TAG
mkdir -p ~/lunar/bin ~/lunar/gateway
cd ~/lunar
git clone --branch "$TAG" --recurse-submodules "https://github.com/$LUNAR_REPO.git" LunarLLMGateway
cd LunarLLMGateway
go build -o ~/lunar/bin/lunar-verify ./cmd/lunar-verify
cd third_party/zkapi
cargo build --locked --release --features zkapi-proof/dev-setup -p zkapi-companion --bin zkapi-walletd
install -m755 target/release/zkapi-walletd ~/lunar/bin/
cd zkapi-clientd
CGO_ENABLED=0 go build -trimpath -o ~/lunar/bin/zkapi-clientd ./cmd/zkapi-clientd

cd ~/lunar
git clone https://github.com/vbuterin/lunarproxy.git
cd lunarproxy
git checkout --detach 6be352de07a6f0f75195868c633818182b33ae50
go build -o ~/lunar/bin/lunarproxy .
```

## 2. Verify and configure one route

### Prototype over Tor

Run Tor on `127.0.0.1:9050`. Get [the three files](OPERATING.md#give-someone-access)
from the operator over a trusted channel and put them in `~/lunar/gateway`.

```sh
cd ~/lunar/gateway
ONION=$(jq -r .privacy_mode.issuer_url lunar-onion.json | sed 's|https://||')
python3 -c 'import base64,sys; sys.stdout.buffer.write(base64.b32decode(sys.argv[1][:56].upper())[:32])' \
  "$ONION" > onion.pub
HTTPS_PROXY=socks5://127.0.0.1:9050 NO_PROXY='' ~/lunar/bin/lunar-verify \
  --url "https://$ONION" --onion-pubkey onion.pub \
  --manifest lunar-onion.json --ca ca.crt --mock-pubkey mock-pubkey --timeout 180s
```

Require `RESULT: MOCK-VERIFIED (NOT A TEE)`. Then write this file and skip to step 3.

```sh
cat > ~/lunar/client.env <<END
ZKAPI_DEPLOYMENT_MANIFEST=$HOME/lunar/gateway/lunar-onion.json
SSL_CERT_FILE=$HOME/lunar/gateway/ca.crt
LUNAR_BIN=$HOME/lunar/bin/zkapi-clientd
LUNAR_TRANSPORT=tor
LUNAR_RELAY=tor://127.0.0.1:9050
LUNAR_MODEL=qwen2.5:7b
END
```

### Phala over TLS

Use the GPU deployment. The CPU rehearsal has no model. You need Docker,
`gh`, util-linux and permission to make private mounts.

1. In `~/lunar/LunarLLMGateway`, create `run/phala`. Get the app ID and gateway
   domain from the operator. Follow [From outside](PHALA.md#from-outside) to
   fetch `ca.crt` and `manifest.json` with TLS passthrough (the `s` after the port).
2. Get `images.env`, `app-compose.json` and the OS image hash from the same
   release. Follow [Verify](PHALA.md#7-verify) in this checkout. Skip the second clone.
   Check the images and compose, then run `lunar-verify` with the local verifier
   and both pins. Require `RESULT: VERIFIED`. This checks the CPU quote, OS,
   compose, manifest and endpoint. Check GPU evidence and earlier deployments
   separately. An earlier deployment could have exposed the key.
3. Write this file. **Always use `clientd.sh` for Phala**, including setup and
   withdrawal. The wallet can otherwise accept public certificates.

```sh
cat > ~/lunar/client.env <<END
ZKAPI_DEPLOYMENT_MANIFEST=$HOME/lunar/LunarLLMGateway/run/phala/manifest.json
SSL_CERT_FILE=$HOME/lunar/LunarLLMGateway/run/phala/ca.crt
SSL_CERT_DIR=/nonexistent
LUNAR_CLIENTD=$HOME/lunar/bin/zkapi-clientd
LUNAR_BIN=$HOME/lunar/LunarLLMGateway/deploy/phala/clientd.sh
LUNAR_TRANSPORT=direct
LUNAR_RELAY=
LUNAR_MODEL=gpt-oss-120b
END
```

In a separate shell, run the [CA isolation checks](PHALA.md#8-use-it) with
`~/lunar/client.env` and the proof directory from step 3. Stop if the wrapper
cannot mount its private directories or either wrapped program accepts a public CA.

## 3. Check the chain and create the wallet

```sh
(
  . ~/lunar/client.env
  case "$LUNAR_TRANSPORT" in
    tor) chain=31337 ;;
    direct) chain=11155111 ;;
  esac
  jq -e --argjson expected "$chain" '
    if .chain_id == $expected and .privacy_mode.ephemeral_key_source == "direct"
    then {deployment_id, chain_id, contract_address}
    else error("unexpected chain or key source") end' "$ZKAPI_DEPLOYMENT_MANIFEST"
)
```

Match all three values against the operator's deployment and the chain ID above.
Keep the original manifest. A new deployment does not carry over your balance.

```sh
(
  set -a
  . ~/lunar/client.env
  exec "$LUNAR_BIN" --config-dir ~/lunar/wallet config --setup --network mainnet \
    --relay-url="$LUNAR_RELAY" --listen 127.0.0.1:8791 \
    --zkapi-binary ~/lunar/bin/zkapi-walletd \
    --proof-setup-dir ~/lunar/LunarLLMGateway/third_party/zkapi/protocol/setup/v2-concession-dev \
    --web-search=false < /dev/null
)
```

Check the printed deployment ID. Press Ctrl-C at `Waiting for the local API to start...`.
The profile is saved. **Back up `~/lunar/wallet` privately.**

```sh
(
  . ~/lunar/client.env
  LUNARPROXY_CONFIG=~/lunar/proxy.json ~/lunar/bin/lunarproxy config \
    --transport "$LUNAR_TRANSPORT" --tor-addr 127.0.0.1:9050 \
    --zkapi-mode mainnet --zkapi-bin "$LUNAR_BIN" \
    --zkapi-config-dir ~/lunar/wallet --zkapi-port 8791 \
    --listen 127.0.0.1:8792 --env-file ~/lunar/client.env
)
```

## 4. Fund and chat

```sh
LUNARPROXY_CONFIG=~/lunar/proxy.json ~/lunar/bin/lunarproxy deposit zkapi
```

Use the printed minimum and address. For Anvil, ask the
[operator to fund it](OPERATING.md#fund-a-user). For Sepolia, send **Sepolia
test ETH only**. The Tor deposit took 16 minutes in our RC4 test. Wait for
`== zkAPI deposit complete` and update your backup. If interrupted, rerun
the deposit command with the same wallet.

**A deposit expires:** it can pay for requests for 30 days, rounded up to the
next midnight UTC. After that anyone can make the vault send the whole deposit,
including what you did not spend, to the operator's treasury, so
[withdraw](#5-withdraw) before then (`claimExpired` and `deposit` in
`third_party/zkapi/protocol/contracts/src/ZkApiVault.sol:452-465,258-261`; the
30 days are `NOTE_TTL_SECONDS` in `deploy/local/chain.env:40` and
`deploy/phala/vault.sh:33`).

```sh
LUNARPROXY_CONFIG=~/lunar/proxy.json ~/lunar/bin/lunarproxy start
```

Leave it running. At `zkapi: daemon ready`, open another terminal. Use a
non-sensitive prompt because lunarproxy prints the start of it locally.

```sh
(
  . ~/lunar/client.env
  jq -nc --arg model "$LUNAR_MODEL" \
    '{model:$model,stream:true,stream_options:{include_usage:true},
      messages:[{role:"user",content:"Say hi."}]}' |
    curl -sS -N http://127.0.0.1:8792/v1/chat/completions \
      -H 'Content-Type: application/json' --data-binary @-
)
```

### What you can be charged

| Model | Input / million | Output / million | Max output tokens |
|---|---:|---:|---:|
| `qwen2.5:7b` | $0.05 | $0.10 | 1,024 |
| `gpt-oss-120b` | $0.10 | $0.50 | 4,096 |

- Both use tier 1. At the local $3,000/ETH rate the wallet authorizes
  **333,334 gwei** (about $1) for a key. The 50,000 gwei setting is a floor
  on that authorization. Sepolia uses a variable rate.
- Normally the bill uses reported tokens. **Missing usage can cost the full
  reservation**, even with `[DONE]`. That counts request bytes plus 64 as input
  tokens and the full allowed output. A dropped connection may still cost money.
- HTTP 402 can mean the requested maximum exceeds the remaining budget.
  Reduce `max_tokens`. Eligible requests within 60 seconds may reuse a key
  and be linked. A fresh proof takes additional time.

## 5. Withdraw

Keep lunarproxy running. Request a quote for the entire private balance.
Replace `0xYOUR_ADDRESS` with your address on the same test chain.

```sh
lunar_withdraw() (
  set -a
  . ~/lunar/client.env
  exec "$LUNAR_BIN" --config-dir ~/lunar/wallet withdraw "$@"
)
lunar_withdraw --to 0xYOUR_ADDRESS --fees wallet
```

If a key is settling, wait about six minutes and retry. The funded address pays
gas and signs a public withdrawal. Timing and totals can link your requests,
deposit and destination, especially with few users. Check the quote and replace
`QUOTE_ID` before approving.

```sh
lunar_withdraw --approve QUOTE_ID
```

Wait for `complete`. Use `lunar_withdraw --resume` after an interruption.
RC4 completed full withdrawals on Anvil over both loopback and Tor.
