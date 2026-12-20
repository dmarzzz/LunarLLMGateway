# Trust model

Who sees what when someone uses a gateway, and what they still have to trust.
There are two setups: the local prototype (a Linux box with Ollama and a local
test chain, no TEE) and the Phala test deployment (a confidential VM on an
H200, Sepolia). [PHALA.md](PHALA.md#what-a-user-has-to-trust) has the full list
for Phala; at [v0.1.0-rc5](https://github.com/dmarzzz/LunarLLMGateway/blob/v0.1.0-rc5/docs/PHALA.md#what-a-user-has-to-trust)
it also covers the encrypted chat key.

## Who sees what

| who | sees | does not see |
|---|---|---|
| the user's own machine | everything. lunarproxy prints the start of every prompt | |
| the user's network provider | that they use Tor, or, on a direct TLS route, which gateway they connect to | prompts |
| Phala's gateway, on the direct TLS route | the client's IP address, time and size of each request | prompts, as long as the client trusts only the VM's own CA |
| the operator, local prototype | **prompts and answers, if they look**: they control the machine. Also time, model, size and cost of each request, and which requests share a key | which deposit paid, unless the amount, the timing or a small number of users gives it away (below); the user's IP address, when they come over Tor |
| the operator, on Phala | time, model, size and cost of each request, and which requests share a key | prompts and answers, if everything in [What users trust](#what-users-trust) holds |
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

What a prompt says, and how it is written, can also identify someone. The gateway
does not change prompts. lunarproxy has an optional rewriter for that, which runs
on the user's side before anything is sent.

## What users trust

| what | why it matters |
|---|---|
| **The dev proving setup, which may have a trapdoor** | One party generated the proving keys and could have kept the secret behind them. Whoever has it can forge every proof, so also withdrawals of other people's deposits. Our client and vault both use this setup. |
| **Test money only** | This follows from the line above. It stays so until there are keys from a multi-party ceremony. The prototype's chain is a private anvil whose ETH is worth nothing; the Phala deployment uses Sepolia. Never send real ETH. |
| The operator, in the local prototype | The attestation is a mock: an ordinary key signs it. It shows that the setup is consistent, not that a TEE runs it. |
| The TEE vendors, on Phala | Intel TDX, NVIDIA confidential computing, and Phala's key service, which holds the disk key. |
| The GPU, on Phala | `lunar-verify` checks the CPU's TDX evidence, not the GPU's. The NVIDIA boot check (confidential-computing mode on) is recorded in the dstack event log; the raw NVIDIA evidence is not served per request, so a user takes dstack OS's word for it. |
| The model weights, on Phala | vLLM loads them by a pinned revision. Nothing in the attestation checks their hash. |
| Our compose and images, on Phala | `lunar-verify` shows which compose and image digests run now, not what is inside the images. GitHub signs where our images were built, and `verify-images.sh` checks that. |
| The app id's history, on Phala | The TLS, CA and onion keys survive upgrades on the VM's disk. A VERIFIED result cannot show that an earlier compose under the same app id did not copy them out. The current H200 app id ran a dev shell first, so it is a test rig; a clean deployment needs a new app id. |
