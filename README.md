<p align="center">
  <img src="docs/assets/banner.webp" width="100%" alt="lunar llm gateway: a moon made of identical dots, and one amber dot crossing to a thin line">
</p>

<h3 align="center">Sell inference from your own GPUs. Get paid without asking who anyone is.</h3>

<p align="center">
  <a href="#put-it-in-front-of-your-model">Put it in front of your model</a> ·
  <a href="docs/USING.md">Use one</a> ·
  <a href="#how-a-paid-request-works">How it works</a> ·
  <a href="#trust-model">Trust model</a> ·
  <a href="docs/PHALA.md">Run it in a TEE</a>
</p>

LunarLLMGateway is the lunar way to serve LLM inference. It sits in front of the
model server you already run and adds private payments through
[zkAPI](https://github.com/ethereum/zkapi). Users deposit ETH once. After that,
each request carries a zero-knowledge proof that some deposit covers it, and the
proof does not say which one.

> [!WARNING]
> **Prototype, test money only (2026-12-18).** Deposit to paid answer works over
> Tor on one GPU machine, with Ollama and a local test chain. That machine is not
> a TEE, so its operator can read prompts. The TEE setup for Phala, with vLLM, is
> written but has not run.

|  | API keys and a card | LunarLLMGateway |
|---|---|---|
| **To start, a user needs** | an account, an email, a card | ETH in a shared vault |
| **Each request carries** | a key tied to that account | a proof that some deposit covers it |
| **You learn** | who sent every request, and what it says | that it is paid, what it cost, and what it says unless you run in a TEE |
| **Users reach you at** | your domain and IP address | an onion address |
| **Their apps see** | an OpenAI-style API | an OpenAI-style API |

## Put it in front of your model

**1.** Get the code. The box with the GPUs runs Linux and needs the
[toolchain](docs/BUILD.md#box-toolchain), Tor and a model server. We have only done
this on one box so far, so please open an issue if yours gets stuck.

```sh
git clone https://github.com/dmarzzz/LunarLLMGateway.git
cd LunarLLMGateway
git submodule update --init third_party/zkapi
```

**2.** Point `deploy/local/keyd.json` at your model and set your price. Anything
with an OpenAI-style API should fit here; we have run it with Ollama.

```json
"upstream_base": "http://127.0.0.1:11434/v1",
"prices": {
  "qwen2.5:7b": {"input_usd_per_mtok": 0.05, "output_usd_per_mtok": 0.1}
},
"tiers": {"qwen2.5:7b": 1}
```

**3.** Start it on your box over ssh, and it prints your onion addresses.

```sh
export OB_HOST=your-gpu-box
scripts/ob 'bash scripts/onion-up.sh'
```

[docs/OPERATING.md](docs/OPERATING.md) covers what to hand to users, logs, keys and
upgrades.

## What users run

Users run [lunarproxy](https://github.com/vbuterin/lunarproxy), unmodified, with our
build of the zkAPI client. Once they have deposited, your model is a local endpoint:

```sh
curl -s http://127.0.0.1:8792/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"qwen2.5:7b","messages":[{"role":"user","content":"hi"}]}'
```

[docs/USING.md](docs/USING.md) has every step, from building the client to
withdrawing what is left.

## What is in the box

- **Metering that holds.** `keyd` reserves the worst-case cost before it forwards a
  request, so a key cannot spend past its cap, even with many streams at once.
- **Short-lived keys.** Each paid session gets a key that expires after 5 minutes.
  Keys are stored only as hashes.
- **No prompts in the gateway's files.** The end-to-end test plants a marker in its
  prompts and fails if any file the gateway writes contains it. Your model server
  keeps its own logs, which the test does not check.
- **Tor, built in.** The gateway publishes its own onion services. It needs no open
  port and no domain.
- **Proof of what runs.** `lunar-verify` checks a TEE's signed evidence against the
  published setup. The prototype signs with a mock key and says so.

## How a paid request works

A user has deposited 1 test ETH and asks one question:

1. lunarproxy on their machine takes an ordinary OpenAI-style request. Our
   `zkapi-clientd` build proves "some deposit in this vault can pay for this",
   without saying which.
2. Our zkAPI server checks the proof. It gets a key from `keyd` that expires
   after 5 minutes and has a spending cap (0.00005 ETH, about $0.15).
3. The question goes to `keyd` over Tor with that key. `keyd` sends it to
   `qwen2.5:7b` and adds the cost to the key.
4. The server settles the key, and the private balance drops by the cost.

In our last test over Tor the deposit took 16 minutes, the first answer 46
seconds and the next two 11 and 30 seconds. Four short requests cost 7 gwei, or
0.000000007 ETH.

## Trust model

### Who sees what

| who | sees | does not see |
|---|---|---|
| the user's own machine | everything. lunarproxy prints the start of every prompt | |
| the user's network provider | that they use Tor | the gateway, prompts |
| the operator, prototype | **prompts and answers, if they look**: they control the machine. Also time, model, size and cost of each request, and which requests share a key | which deposit paid, unless the amount, the timing or a small number of users gives it away (below); the user's IP address, when they come over Tor |
| the operator, on Phala (planned) | time, model, size and cost | prompts and answers, if everything in the next table holds |
| anyone who reads the chain | the deposit, and the withdrawal with its amount and destination | what was asked |

The payment proof does not name the deposit, but that hides a user only among the
people who use the same vault. If there is one depositor, the operator knows that
every request is theirs. With few, two things can still connect requests to a
deposit and to the address it is withdrawn to:

- **The amount.** Deposit minus payout is on the chain, and it is exactly what
  that user spent. The operator can look for logged requests whose costs add up
  to it.
- **The timing.** Requests that start soon after a deposit and stop just before a
  withdrawal probably belong to it.

### What users trust

| what | why it matters |
|---|---|
| **The dev proving setup, which may have a trapdoor** | One party generated the proving keys and could have kept the secret behind them. Whoever has it can forge every proof, so also withdrawals of other people's deposits. Our client and vault both use this setup. |
| **Test money only** | This follows from the line above. It stays so until there are keys from a multi-party ceremony. The prototype's chain is a private anvil whose ETH is worth nothing. Never send real ETH to an address it shows. |
| The operator, in the prototype | The attestation is a mock: an ordinary key signs it. It shows that the setup is consistent, not that a TEE runs it. |
| The TEE vendors, on Phala | Intel TDX, NVIDIA confidential computing, and Phala's key service, which holds the disk key. |
| Our compose, on Phala | `lunar-verify` shows that the published compose runs now. It cannot show that an earlier version under the same app id did not leak the keys. GitHub signs where our images were built. |

[docs/PHALA.md](docs/PHALA.md#what-a-user-has-to-trust) has the full list for
Phala.

## Architecture

```
 user's machine                            the operator's box
 --------------                            ------------------

 chat app                                  our Tor (three onion services)
    | OpenAI API                                |
 lunarproxy                                  edge (TLS)
    |                                           |
 zkapi-clientd                                  +-- rpc ----> anvil: vault contract
 zkapi-walletd (wallet, proofs)                 |
    |                                           +-- server -> zkAPI serverd, indexer
    +---------- Tor -------------------->       |
                                                +-- keyd ---> keyd ---> Ollama (model)
                                                          \-> attest (/attestation)

                                           serverd ----> keyd: make, read, delete keys
                                           challenger -> signer -> vault: stops exits
                                                         with an outdated balance
```

| path | what |
|---|---|
| `cmd/edge` | the TLS front; forwards a fixed list of paths |
| `cmd/keyd` | short-lived keys with a cap, metering, model proxy |
| `cmd/attest`, `cmd/lunar-verify` | serve and check the attestation |
| `third_party/zkapi` | our zkAPI fork, branch `lunar` |
| `scripts/` | run the prototype on orbital-one |
| `deploy/` | settings of the prototype, images and compose for Phala |

## Quickstart

- **Use it:** [docs/USING.md](docs/USING.md)
- **Run it:** [docs/OPERATING.md](docs/OPERATING.md). To check it:
  `OB_NOSYNC=1 scripts/ob 'bash scripts/stack-status.sh'`
- **Test it:** `scripts/ob 'bash scripts/check.sh'` runs the Go tests.
  [tests/e2e/README.md](tests/e2e/README.md) describes the test with a real
  deposit, chat and withdrawal. That one **deletes the chain and every balance
  on it**.
- **Run it on Phala:** [docs/PHALA.md](docs/PHALA.md)

More: [DESIGN.md](DESIGN.md) (decisions), [docs/BUILD.md](docs/BUILD.md)
(toolchain and zkAPI build), [docs/VERIFIER_SPEC.md](docs/VERIFIER_SPEC.md)
(zkAPI interfaces).
