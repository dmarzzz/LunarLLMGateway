<p align="center">
  <img src="docs/assets/banner.avif" width="100%" alt="lunar llm gateway, over a map of the Moon's south pole: sunlight circles the terrain and never reaches the outlined craters, where small colored lights sit in the dark">
</p>

<!-- demo video -->

<h3 align="center">Serve inference privately and anonymously, from a machine anyone can check.</h3>

[Lunar Proxy](https://github.com/vbuterin/lunarproxy) gives a user one
OpenAI-compatible API on their own device. It can rewrite prompts locally before
they leave, reaches models over Tor, and pays through
[zkAPI](https://github.com/ethereum/zkapi).

LunarLLMGateway is the other end: what you run next to your GPUs so Lunar Proxy
users can reach your model.

- The model and the gateway run inside one confidential VM, so the operator does
  not get the prompts.
- Each session is paid with a zero-knowledge proof that some deposit in a shared
  vault covers it. The proof does not say which deposit, and there are no accounts.
- The VM publishes an attestation, and `lunar-verify` checks it against the
  published release.

> [!WARNING]
> **A test deployment, on Sepolia, with test ETH only.** One Phala H200 runs
> `gpt-oss-120b` with
> [v0.1.0-rc5](https://github.com/dmarzzz/LunarLLMGateway/tree/v0.1.0-rc5)
> until its rental ends on 2026-12-23 at 23:00 UTC. After that no public
> gateway is running.
> Deposit, paid chat, settlement and withdrawal have run on this machine.
> There is no mainnet deployment. The zkAPI proving setup is a development one,
> and whoever made it may be able to forge proofs. This machine's app id ran a
> dev shell before the current release, so treat it as a test rig.

## What it hides, and what still leaks

| | hidden from the operator | still visible |
|---|---|---|
| **Prompts** | TLS ends inside the VM. The gateway writes no prompt text, and container logs are closed. | Time and size of every request. On this test rig the operator could have kept the VM's TLS key under the earlier dev shell; only a new app id rules that out. |
| **Payer** | The proof names no deposit. | The cost of each request and which requests share a 5-minute key. Deposits and withdrawals are public on chain, so with few depositors the amounts and timing can point to one. Today there are few. |
| **Network** | Lunar Proxy reaches the gateway over Tor, so Phala's gateway sees a Tor exit, not the client's IP (tested on the H200 on 2026-12-21; some Tor requests timed out, and the deposit was made without Tor). | Without Tor, Phala's gateway sees the client's IP. The H200's own onion services are not in its manifest yet. |
| **Wording** | Lunar Proxy's optional rewriter runs locally and blurs writing style by translating the prompt through another language and back. | It does not remove names or details. The gateway does not change prompts. What a prompt says can still identify who wrote it. |

`lunar-verify` checks the Intel TDX quote, the OS image, the compose hash, and
that the TLS key (and in rc5 the chat encryption key) is the one bound in the
quote. It does not check the GPU's own NVIDIA evidence: the boot-time NVIDIA
check, with confidential-computing mode on, is recorded in the dstack event
log, but the raw evidence is not served per request. It also does not check the
model weights, what is inside the images (`verify-images.sh` checks GitHub's
signed build provenance), or composes that ran earlier under the same app id.
The full list is in [docs/TRUST.md](docs/TRUST.md).

## What is in this repo

| part | what it does | ours or upstream |
|---|---|---|
| `cmd/edge` | TLS front inside the VM; forwards a fixed list of paths | ours |
| `cmd/keyd` | issues short-lived capped keys, meters each request, proxies to the model; stores only key hashes | ours |
| `cmd/attest` | serves `/attestation`: a TDX quote bound to the caller's nonce, with the dstack event log | ours |
| `cmd/lunar-verify` | checks that attestation against a published release, on the user's machine | ours |
| `third_party/zkapi` | zkAPI server, indexer, challenger, signer, vault contract, and the client (`zkapi-clientd`, `zkapi-walletd`) | **fork**: [dmarzzz/zkapi](https://github.com/dmarzzz/zkapi/tree/lunar) of [ethereum/zkapi](https://github.com/ethereum/zkapi), pinned at [`ed14d8a`](https://github.com/dmarzzz/zkapi/commit/ed14d8a454655bc8fabc1651a5aff72d3eb5bc8d), one commit ahead of its `lunar` branch ([zkapi#1](https://github.com/dmarzzz/zkapi/pull/1)). The changes let the client follow a self-hosted manifest and take session keys from `keyd`. |
| `deploy/phala` | the compose for Phala Cloud (dstack, Sepolia, vLLM) | ours; vLLM and nginx are upstream images pinned by digest |
| `deploy/local`, `scripts/` | run the stack on a Linux box with Ollama, Anvil and Tor | ours |
| Lunar Proxy | the user's local API | **upstream** [vbuterin/lunarproxy](https://github.com/vbuterin/lunarproxy), unmodified and not in this repo |

## Try the metering service alone

With Go 1.26+ and any OpenAI-compatible model server, `keyd` runs by itself on
loopback. Set `upstream_base` and the model id in
[`deploy/local/keyd.json`](deploy/local/keyd.json) first; the default is Ollama
with `qwen2.5:7b`.

```sh
KEYD_MANAGEMENT_KEY="$(openssl rand -hex 32)" go run ./cmd/keyd \
  --config deploy/local/keyd.json --state-dir run/standalone
```

`curl -fsS http://127.0.0.1:18722/readyz` in another terminal answers once the
model server lists the model. This is the private management port, so keep it on
loopback. There are no payments, TLS or attestation in this mode; the full
setups below add them.

## Docs

- Use a gateway: [docs/USING.md](docs/USING.md)
- Run one on a Linux box: [docs/OPERATING.md](docs/OPERATING.md), with the
  short version in [docs/HOW-IT-WORKS.md](docs/HOW-IT-WORKS.md#put-it-in-front-of-your-model)
- Run one on Phala: [docs/PHALA.md](docs/PHALA.md)
- A request step by step, and the architecture: [docs/HOW-IT-WORKS.md](docs/HOW-IT-WORKS.md)
- Who sees what, and what users trust: [docs/TRUST.md](docs/TRUST.md)
- Toolchain and zkAPI build: [docs/BUILD.md](docs/BUILD.md). zkAPI interfaces:
  [docs/VERIFIER_SPEC.md](docs/VERIFIER_SPEC.md). Decisions: [DESIGN.md](DESIGN.md)

---

The header shows the Moon's south pole, drawn from NASA
[LOLA elevation data](https://pgda.gsfc.nasa.gov/products/90). The outlined craters
are permanently shadowed regions, where sunlight never arrives.
