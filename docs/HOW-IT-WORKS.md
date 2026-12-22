# How it works

How a paid request travels, what the parts are, and how to run the gateway on
your own Linux box. The [README](../README.md) has the summary;
[TRUST.md](TRUST.md) has who sees what.

## A request, step by step

This is the local prototype (Ollama, a local test chain, Tor), as tested on
2026-12-18. On Phala the chain is Sepolia, the model server is vLLM serving
`gpt-oss-120b`, and the spending cap and prices differ; see
[PHALA.md](PHALA.md#what-runs-where).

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

## Architecture

The local prototype. [PHALA.md](PHALA.md#what-runs-where) maps each process to
its container on Phala.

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

## Put it in front of your model

**1.** Get the code. The box with the GPUs runs Linux and needs the
[toolchain](BUILD.md#box-toolchain), Tor and a model server. We have only done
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
scripts/ob --sync 'bash scripts/onion-up.sh'
```

`--sync` copies this checkout to the box first; without it `scripts/ob` only runs
the command there.

[docs/OPERATING.md](OPERATING.md) covers what to hand to users, logs, keys and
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

[docs/USING.md](USING.md) has every step, from building the client to
withdrawing what is left.

## Quickstart

- **Use it:** [docs/USING.md](USING.md)
- **Run it:** [docs/OPERATING.md](OPERATING.md). To check it:
  `scripts/ob 'bash scripts/stack-status.sh'`
- **Test it:** `scripts/ob 'bash scripts/check.sh'` runs the Go tests.
  [tests/e2e/README.md](../tests/e2e/README.md) describes the test with a real
  deposit, chat and withdrawal. That one **deletes the chain and every balance
  on it**.
- **Run it on Phala:** [docs/PHALA.md](PHALA.md)

More: [DESIGN.md](../DESIGN.md) (decisions), [docs/BUILD.md](BUILD.md)
(toolchain and zkAPI build), [docs/VERIFIER_SPEC.md](VERIFIER_SPEC.md)
(zkAPI interfaces).
