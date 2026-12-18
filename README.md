<p align="center">
  <img src="docs/assets/banner.avif" width="100%" alt="lunar llm gateway, over a map of the Moon's south pole: sunlight circles the terrain and never reaches the outlined craters, where small colored lights sit in the dark">
</p>

<h3 align="center">Serve the model on your GPUs without asking who is using it.</h3>

<p align="center">
  <a href="#what-it-hides-and-what-it-does-not">What it hides</a> ·
  <a href="#how-a-request-works">How it works</a> ·
  <a href="#put-it-in-front-of-your-model">Run it</a> ·
  <a href="docs/USING.md">Use one</a> ·
  <a href="#trust-model">Trust model</a>
</p>

LunarLLMGateway turns a model server you already run into a private inference
endpoint. It is built for people who use
[lunarproxy](https://github.com/vbuterin/lunarproxy): their apps talk to an
OpenAI-style API on their own machine, and the requests reach your GPUs over Tor.
Each session is paid for with a [zkAPI](https://github.com/ethereum/zkapi) proof.
It shows that some deposit in a shared vault covers the cost, and does not say
which one. Nobody needs an account.

> [!WARNING]
> **Prototype, test money only (2026-12-18).** Deposit to paid answer works over
> Tor on one GPU machine, with Ollama and a local test chain. That machine is not
> a TEE, so its operator can read prompts. The TEE setup for Phala, with vLLM, is
> written but has not run.

## What it hides, and what it does not

Three things can give a user away to whoever runs the model: the network, the
payment and the prompt itself. The gateway treats each one separately.

| | what the gateway does | what you, the operator, can still see |
|---|---|---|
| **Network** | It is reached through Tor onion services, so no client IP address arrives. | The time and size of every request. |
| **Payment** | It checks a zero-knowledge proof, then issues a key that expires after 5 minutes. | What each request cost, and which requests share a key. With few users, amounts and timing can [point to a deposit](#who-sees-what). |
| **Prompt** | It writes no prompts to its own files. Running it in a TEE, so that you cannot read them in memory either, is planned and [rests on more trust](#what-users-trust). | In the prototype, every prompt and answer, if you look. Your model server may also log them. |

What a prompt says, and how it is written, can also identify someone. The gateway
does not change prompts. lunarproxy has an optional rewriter for that, which runs
on the user's side before anything is sent.

## How a request works

A user has deposited 1 test ETH and asks one question:

1. lunarproxy on their machine takes an ordinary OpenAI-style request. Our
   `zkapi-clientd` build proves "some deposit in this vault can pay for this",
   without saying which.
2. Our zkAPI server checks the proof. It gets a key from `keyd` that expires
   after 5 minutes and has a spending cap (0.00005 ETH, about $0.15).
3. The question goes to `keyd` over Tor with that key. `keyd` sends it to
   `qwen2.5:7b` and adds the cost to the key.
4. The server settles the key, and the private balance drops by the cost.

In our last test over Tor the deposit took 14 minutes and the first answer 65
seconds. Two more in the same conversation took 9 seconds each, and a new
conversation 51 seconds. The four short requests cost 7 gwei, or 0.000000007 ETH.

## Put it in front of your model

**1.** Get the code. The box with the GPUs runs Linux and needs the
[toolchain](docs/BUILD.md#box-toolchain), Tor and a model server. We have only done
this on one box so far, so please open an issue if yours gets stuck.

```sh
git clone https://github.com/dmarzzz/LunarLLMGateway.git
cd LunarLLMGateway
git submodule update --init third_party/zkapi
```

**2.** Point `deploy/local/keyd.json` at your model and set its price. Anything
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
build of the zkAPI client. Once they have deposited, your model is a
local endpoint:

```sh
curl -s http://127.0.0.1:8792/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"qwen2.5:7b","messages":[{"role":"user","content":"hi"}]}'
```

[docs/USING.md](docs/USING.md) has every step, from building the client to
withdrawing what is left.

## What is in the box

- **Onion services.** The gateway publishes its own. It needs no open port and no
  domain.
- **Short-lived keys.** `keyd` issues one for each paid session and stores only its
  hash.
- **Spending caps.** `keyd` reserves the worst-case cost before it forwards a
  request, so a key cannot spend past its cap, even with many streams at once.
- **A test for prompt leaks.** The end-to-end test plants a marker in its prompts and
  fails if any file the gateway writes contains it. Your model server keeps its own
  logs, which the test does not check.
- **Attestation.** `lunar-verify` checks a TEE's signed evidence against the
  published setup. The prototype signs with a mock key and says so.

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

---

Header: the Moon's south pole, drawn from NASA
[LOLA elevation data](https://pgda.gsfc.nasa.gov/products/90). The outlined craters
are permanently shadowed regions, where sunlight never arrives.
