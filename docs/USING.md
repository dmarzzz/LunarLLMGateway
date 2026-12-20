# Using the gateway

This guide takes you from nothing to a paid chat over Tor, and back out again.
It is for the prototype on orbital-one. For a gateway on Phala, read
[PHALA.md](PHALA.md#7-verify) as well: there the client needs one more
protection.

**Before you start:**

- **Test money only.** The proving setup may have a trapdoor: whoever has it can
  take every deposit. See the [trust model](../README.md#trust-model).
- **The programs call our network "Ethereum Mainnet".** They know only two
  names, and we use that slot for our test chain. Never send real ETH to the
  address they show.
- **The prototype has no TEE.** The operator can read your prompts.
- **With few users, payments are not anonymous.** The operator can often work out
  which requests are yours. See
  [who sees what](../README.md#who-sees-what).

## What you need

- A Linux machine. lunarproxy builds only there, and on macOS `zkapi-clientd`
  does not accept our certificate.
- Tor, running, with its SOCKS port on 127.0.0.1:9050 (the default).
- git, Go 1.25 or newer, a C compiler, `rustup`, `curl`, `jq` and `python3`.
  The fork picks its own Rust version.
- From the operator ([how they make these](OPERATING.md#give-someone-access)):

| file | what |
|---|---|
| `lunar-onion.json` | the manifest: vault address, onion addresses, keys |
| `ca.crt` | the CA that signed the gateway's certificate |
| `mock-pubkey` | the key that signs the mock attestation |

Get them over a channel you trust. Whoever can change them can send you to
another gateway. Put them in `~/lunar/gateway`:

```sh
mkdir -p ~/lunar/bin ~/lunar/gateway
cd ~/lunar
ls gateway
```

## 1. Build the client

You need our build of `zkapi-clientd` and of its wallet, `zkapi-walletd`. The
stock ones know only Open Anonymity's own networks.

The source is branch `lunar` of `dmarzzz/zkapi`:

```sh
cd ~/lunar
git clone --branch lunar https://github.com/dmarzzz/zkapi.git
```

Build both programs. `zkapi-proof/dev-setup` makes the wallet accept the dev
proving setup that our vault uses:

```sh
cd ~/lunar/zkapi
cargo build --locked --release --features zkapi-proof/dev-setup -p zkapi-companion --bin zkapi-walletd
install -m755 target/release/zkapi-walletd ~/lunar/bin/
cd zkapi-clientd
CGO_ENABLED=0 go build -trimpath -o ~/lunar/bin/zkapi-clientd ./cmd/zkapi-clientd
```

lunarproxy is the stock one. We tested commit `6be352de07a6`:

```sh
cd ~/lunar
git clone https://github.com/vbuterin/lunarproxy
cd lunarproxy
go build -o ~/lunar/bin/lunarproxy .
```

## 2. Verify the attestation

Do this before you deposit or send a prompt. It asks the gateway, over Tor, to
sign a fresh random number together with its manifest and its onion key.

```sh
cd ~/lunar
git clone https://github.com/dmarzzz/LunarLLMGateway.git
cd LunarLLMGateway
go build -o ~/lunar/bin/lunar-verify ./cmd/lunar-verify
```

An onion address contains the gateway's public key. This writes that key to a
file and checks against it:

```sh
cd ~/lunar/gateway
ONION=$(jq -r .privacy_mode.issuer_url lunar-onion.json | sed 's|https://||')
python3 -c 'import base64,sys; sys.stdout.buffer.write(base64.b32decode(sys.argv[1][:56].upper())[:32])' \
  "$ONION" > onion.pub
HTTPS_PROXY=socks5://127.0.0.1:9050 NO_PROXY='' ~/lunar/bin/lunar-verify \
  --url "https://$ONION" --onion-pubkey onion.pub \
  --manifest lunar-onion.json --ca ca.crt --mock-pubkey mock-pubkey --timeout 180s
```

Every line must say `PASS`, and the result must be:

```
RESULT: MOCK-VERIFIED (NOT A TEE)
```

This shows that the gateway holds that onion key, uses your manifest and has the
mock key you were given. It shows **nothing** about which code runs or who can
read your prompts. Only a gateway on Phala can show that, with the result
`VERIFIED` from the command in [PHALA.md](PHALA.md#7-verify).

If any line says `FAIL`, stop and ask the operator.

## 3. Configure

### The env file

lunarproxy passes this file to `zkapi-clientd`. Use absolute paths and no quotes
in it; the command below fills them in.

```sh
cat > ~/lunar/client.env <<END
ZKAPI_DEPLOYMENT_MANIFEST=$HOME/lunar/gateway/lunar-onion.json
SSL_CERT_FILE=$HOME/lunar/gateway/ca.crt
END
```

| variable | meaning |
|---|---|
| `ZKAPI_DEPLOYMENT_MANIFEST` | use this network instead of the built-in one |
| `SSL_CERT_FILE` | accept certificates signed by the gateway's CA |

### The wallet profile

```sh
(set -a; . ~/lunar/client.env; set +a
~/lunar/bin/zkapi-clientd --config-dir ~/lunar/wallet config --setup --network mainnet \
  --relay-url tor://127.0.0.1:9050 --listen 127.0.0.1:8791 \
  --zkapi-binary ~/lunar/bin/zkapi-walletd \
  --proof-setup-dir ~/lunar/zkapi/protocol/setup/v2-concession-dev \
  --web-search=false < /dev/null)
```

The output must name the deployment `lunar-local-31337`. When it says
`Waiting for the local API to start...`, press Ctrl-C. The profile is saved by
then, and the next step does the rest.

`~/lunar/wallet` now holds your wallet. **Back it up. If you lose it, you lose
the balance.**

### lunarproxy

```sh
~/lunar/bin/lunarproxy config \
  --transport tor --tor-addr 127.0.0.1:9050 \
  --zkapi-mode mainnet --zkapi-bin ~/lunar/bin/zkapi-clientd \
  --zkapi-config-dir ~/lunar/wallet --zkapi-port 8791 \
  --listen 127.0.0.1:8792 --env-file ~/lunar/client.env
```

| flag | why |
|---|---|
| `--transport tor`, `--tor-addr` | go through your Tor; the gateway's addresses are onions |
| `--zkapi-mode mainnet` | the slot that the manifest replaces. `testnet` would ask for a password |
| `--zkapi-bin` | our build, not the stock one |
| `--zkapi-config-dir`, `--zkapi-port` | the profile above and its port |
| `--listen 127.0.0.1:8792` | lunarproxy's default, 8790, is the wallet's port |
| `--env-file` | the manifest and the CA |

There is no flag for the onion endpoint itself. It comes from the manifest.

## 4. Fund

```sh
~/lunar/bin/lunarproxy deposit zkapi
```

It prints an address and the minimum, about 0.006 ETH. Send the address to the
operator, who has the test chain's ETH and
[sends you some](OPERATING.md#fund-a-user). Leave the command running: it sees
the money arrive and deposits it. Over Tor that took us 16 minutes.

It is done when it prints `== zkAPI deposit complete`. If it stops early, run the
same command again; it continues where it was.

## 5. Chat

```sh
~/lunar/bin/lunarproxy start
```

Leave it running. When it prints `zkapi: daemon ready`, use another terminal:

```sh
curl -s http://127.0.0.1:8792/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"qwen2.5:7b","messages":[{"role":"user","content":"hi"}]}' | jq .
```

Any OpenAI-style app works with the base URL `http://127.0.0.1:8792/v1` and the
model `qwen2.5:7b`. That is the model of the prototype. A gateway from
`deploy/phala/compose.yml` serves `gpt-oss-120b`; `/v1/models` lists what a
gateway has.

What to expect:

- The first answer takes about a minute over Tor. A new conversation gets a new
  proof, key and Tor circuit, so its first answer is slow as well.
- The model costs $0.05 per million input tokens and $0.10 per million output
  tokens, at a fixed $3000 per ETH.
- An answer is at most 1024 tokens long, even if you ask for more with
  `max_tokens`.
- One key can spend at most 0.00005 ETH. A request that could cost more, for
  example with a huge `max_tokens`, gets a 402 error and costs nothing.
- Requests that continue a conversation within 60 seconds can share a key, so the
  operator sees that they belong together.
- lunarproxy prints the first words of each prompt on your terminal. If you
  redirect its output to a file, they are in that file.

## 6. Withdraw

You always withdraw the whole private balance. Keep `lunarproxy start` running
and use another terminal. Ask for a quote first, with your own address for
`0xYOUR_ADDRESS`:

```sh
lunar_withdraw() {
  (set -a; . ~/lunar/client.env; set +a
  ~/lunar/bin/zkapi-clientd --config-dir ~/lunar/wallet withdraw "$@")
}
lunar_withdraw --to 0xYOUR_ADDRESS --fees wallet
```

Nothing is sent yet. Check the amount and the destination. The output ends with
the command to approve; run it through the same function:

```sh
lunar_withdraw --approve QUOTE_ID
```

It is done when it prints `complete`. To see the state or to continue after an
interruption:

```sh
lunar_withdraw --fees wallet
lunar_withdraw --resume
```

- If there is no quote because a request is still settling, wait about 6 minutes
  and ask again. Keys live for 5 minutes.
- The address you funded pays the network fee. If the quote asks for more ETH
  there, the operator can send it as before.
- **A withdrawal is public.** That same address signs it, so anyone who reads the
  chain can connect your deposit with your destination.
- **A withdrawal can connect your requests to you.** The payment proofs do not
  name your deposit, but deposit minus payout is exactly what you spent. With few
  users, the operator can match that total, or the time you deposit and withdraw,
  to the requests in its logs. If you are the only depositor, it knows without
  matching. Since you always withdraw everything, you cannot hide the total.
  Waiting before you withdraw blurs only the timing.
- Our tests withdraw on the box itself. Over Tor this is the same command, but we
  have not tested it.

If the operator is gone or refuses, zkAPI can also exit directly through the
vault, with `--escape`. On this prototype the operator also runs the chain, so
that helps only on a public chain.

## If something fails

| what you see | cause |
|---|---|
| `zkapi-walletd companion is not installed` | the path in `--zkapi-binary` is wrong |
| `x509: certificate signed by unknown authority` | `SSL_CERT_FILE` is missing or is not the operator's current `ca.crt` |
| the manifest `does not match` | the operator made a new deployment or new onion addresses. Get the new files and start with a new `--config-dir`. Balances do not move to a new deployment |
| `tor is not reachable` | Tor is not running, or not on the `--tor-addr` port |
| HTTP 402 | the request could cost more than the key's cap. Lower `max_tokens` |
| HTTP 502 with code `upstream_error` | a read of the gateway or its chain failed before your question was sent. Nothing was charged. Send it again |
| HTTP 502 with code `inference_transport_failed` | the connection to the model broke. If your question had already been sent, it may have been charged. It is never sent twice by itself |
| no connection to the onions | check the [gateway's status](OPERATING.md#status) with the operator |
