# LunarLLMGateway

LunarLLMGateway is a self-hosted LLM endpoint that people pay for privately.
They reach it over Tor with an unmodified
[lunarproxy](https://github.com/vbuterin/lunarproxy) and pay from a private ETH
balance in a [zkAPI](https://github.com/ethereum/zkapi) vault. The payment proof
does not tell the operator which deposit it spends. It is built to run inside a
TEE, so that users can check which code handles their prompts.

**Status, 2026-12-18.** It runs as a prototype on one ordinary machine,
orbital-one, with a local test chain and **no TEE**. The files to run it on
Phala exist, but nothing has run there yet. **Use test money only, and send no
prompt that the operator may not read.**

## Example

A user deposits 1 test ETH and asks one question:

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
| your own machine | everything. lunarproxy prints the start of every prompt | |
| your network provider | that you use Tor | the gateway, prompts |
| the operator, prototype | **prompts and answers, if they look**: they control the machine. Also time, model, size and cost of each request, and which requests share a key | which deposit paid; your IP address, when you come over Tor |
| the operator, on Phala (planned) | time, model, size and cost | prompts and answers, if everything in the next table holds |
| anyone who reads the chain | the deposit, and the withdrawal with its amount and destination | what you asked |

Payments are private only among the people who use the same vault. If you are
the only depositor, the operator knows that every request is yours.

### What you trust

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
- **Run it:** [docs/OPERATING.md](docs/OPERATING.md). In short, from this
  directory:

  ```sh
  git submodule update --init third_party/zkapi
  scripts/ob 'bash scripts/onion-up.sh'
  OB_NOSYNC=1 scripts/ob 'bash scripts/stack-status.sh'
  ```

- **Test it:** `scripts/ob 'bash scripts/check.sh'` runs the Go tests.
  [tests/e2e/README.md](tests/e2e/README.md) describes the test with a real
  deposit, chat and withdrawal. That one **deletes the chain and every balance
  on it**.
- **Run it on Phala:** [docs/PHALA.md](docs/PHALA.md)

More: [DESIGN.md](DESIGN.md) (decisions), [docs/BUILD.md](docs/BUILD.md)
(toolchain and zkAPI build), [docs/VERIFIER_SPEC.md](docs/VERIFIER_SPEC.md)
(zkAPI interfaces).
