# Trust model

Who sees what when someone uses a gateway, and what they still have to trust.
There are two setups: the local prototype (a Linux box with Ollama and a local
test chain, no TEE) and the Phala test deployment (a confidential VM on an
H200, Sepolia). [PHALA.md](PHALA.md#what-a-user-has-to-trust) has the full list
for Phala; at [v0.1.0-rc5](https://github.com/dmarzzz/LunarLLMGateway/blob/v0.1.0-rc5/docs/PHALA.md#what-a-user-has-to-trust)
it also covers the encrypted chat key. [Shapes](#shapes) states the same for
each way the parts can be arranged, including two that are not built, and
[Sticky sessions and prompt caches](#sticky-sessions-and-prompt-caches) covers
what a provider's router would get.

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

## Shapes

A shape is where the parts sit: which machine ends TLS, whether `keyd` is in the
request path, and whether the model runs inside the same confidential VM. One
shape runs today. Two more are written down here before anyone builds them, so
that what each party would see is fixed first.

| shape | status |
|---|---|
| [Whole box in one confidential VM](#whole-box-in-one-confidential-vm) | Runs today, as one test deployment on Sepolia. |
| [`keyd` in front of a provider's load balancer](#keyd-in-front-of-a-providers-load-balancer-no-confidential-vm) | Not built. It needs the payment side running on a public chain outside Phala. |
| [Adapter onto a provider's key system](#adapter-onto-a-providers-key-system-keyd-not-in-the-path) | Not built. It needs the same payment side, and an adapter for that key system. |

A note is one deposit in the vault. A key is the short-lived, capped credential
that one payment proof buys. The payment side is the zkAPI server (`serverd`),
the indexer, the challenger, the signer and the manifest. Line numbers are those
of v0.1.0-rc5 and of the zkAPI fork at its pinned commit `ed14d8a`, which is the
submodule `third_party/zkapi`.

Two things are the same in every shape, because they come from the client, the
zkAPI server and the vault: which requests are linked, and what the chain shows.

### Which requests are linked, and for how long

Requests made with the same key are linked to each other for everyone who sees
the key or its hash. `keyd` writes the first 8 hex characters of the key's hash
with every request (`internal/keyd/logging.go:13-19,28-39`). Three rules decide
how many requests share a key.

- **The server accepts a key for 300 seconds.** `serverd` asks for an expiry of
  now plus the lease lifetime
  (`third_party/zkapi/crates/zkapi-serverd/src/processor_v2.rs:1417`), which is
  300 in both deployments (`deploy/local/stack.env:21`,
  `deploy/phala/compose.yml:43`). `keyd` refuses the key from that second on and
  cuts a stream that is still running (`internal/keyd/keys.go:58-61`,
  `internal/keyd/meter.go:134,182-186`).
- **The client reuses a key only for requests that start inside a fixed
  window.** The window is counted from the moment the client accepted the key.
  It is 60 seconds by default
  (`third_party/zkapi/zkapi-clientd/internal/config/config.go:24`), and
  `--key-reuse-window-seconds` sets it from 0 to 300 (lines 25 and 228-229 of
  the same file), where 0 means a new key for every request. The window does not
  slide: its end is computed once, when the key is accepted, and capped one
  second before the key expires
  (`third_party/zkapi/zkapi-clientd/internal/zkapi/client.go:857-868`). Later
  requests only compare the clock with that end (`client.go:737-743`). Reuse
  also needs the same budget tier and a previous answer that was read to its end
  (`client.go:739-740,581-587`). A request that starts inside the window may run
  past it, until the key expires.
- **Over Tor, a new conversation gets a new key.** When the client's relay is
  `tor://`, it compares each request's messages with those of the request
  before. If the earlier messages are not a prefix of the new ones, it takes a
  new Tor identity and drops the key it held, inside the window or not
  (`third_party/zkapi/zkapi-clientd/internal/zkapi/conversation.go:61-91`,
  `client.go:514-521`). It remembers only the previous request, so two chats
  used in turn change key at every switch (`conversation.go:15-19`). Without
  Tor, requests from different chats and different local programs share a key
  inside the window
  (`third_party/zkapi/zkapi-clientd/cmd/zkapi-clientd/main.go:601-604`).

With the default settings a key therefore links the requests that start within
60 seconds of its issue, and never more than 300 seconds of traffic. The client
sends one request at a time (`client.go:491-499`), so these are consecutive
requests, not parallel ones.

Across keys, the payment proof is built so that the server cannot connect two
keys of one note to each other or to the deposit. We take that from the
protocol's own privacy note (`third_party/zkapi/protocol/PROTOCOL.md`) and have
not checked the circuit against it. Three things connect keys anyway:

- **Timing.** A wallet gets its next key only after the previous one has
  settled, and its client waits for that (`client.go:762-796`). With few users,
  a key issued just after another one settles probably belongs to the same
  wallet.
- **Content, wherever the prompt can be read.** Each turn of a chat sends the
  earlier turns again, so whoever reads prompts links a conversation across keys
  by its text.
- **The client's IP address, wherever it is visible.** The same address buys the
  keys and sends the chats.

### What the chain shows

Every shape uses the same vault contract,
`third_party/zkapi/protocol/contracts/src/ZkApiVault.sol`, so the chain shows
the same in each. Anyone can read it, so nothing here is a promise.

- A deposit is a public transaction from the funded address. Its event gives the
  note's number, amount and expiry (`ZkApiVault.sol:247-271`).
- A withdrawal names the note it closes, the amount paid out and the destination
  (`ZkApiVault.sol:276-296`). Deposit and withdrawal are therefore tied to each
  other on the chain. The difference between them goes to the operator's
  treasury in the same transaction (line 294) and is exactly what that note
  spent.
- An escape, the exit that needs no cooperation from the operator, shows the same
  fields when it starts (`ZkApiVault.sol:301-348`).
- No transaction is made for a request or for a key. Settling a key is a
  signature from `serverd`, off the chain. The one exception is an escape that
  the challenger contests: that transaction publishes the public inputs of one
  request proof, which include its time and its budget
  (`ZkApiVault.sol:355,384`; the fields are listed in
  `third_party/zkapi/docker/aws/signer/signer.mjs:18`).

The chain does not show which requests a note paid for. With few depositors the
amount and the timing can still give it away, as [Who sees what](#who-sees-what)
describes. Today there are few.

### Whole box in one confidential VM

**Status: runs today**, as one test deployment: a Phala H200 with release
v0.1.0-rc5 and Sepolia test ETH only ([README](../README.md)). `edge`, `keyd`,
the model server, the payment side and the chain relay are services of one
compose file inside one VM (`deploy/phala/compose.yml`).

| | who sees it | checkable, or a promise |
|---|---|---|
| Prompts and answers | The user's machine, and the code inside the VM: TLS ends in `edge`, and `keyd` forwards to vLLM, a service of the same compose (`deploy/phala/compose.yml:74,392-411`). Not the operator and not Phala's gateway, if everything in [What users trust](#what-users-trust) holds. | Attested: `lunar-verify` checks the TDX quote, the OS image, the compose hash, and that the TLS key is the one bound in the quote. Not checked: what is inside the images, the model weights, the GPU's own evidence, and composes that ran earlier under the same app id. On this test rig a dev shell ran first, so the last one is open. |
| Client's IP address | Phala's gateway, on the direct TLS route, on every connection: chain relay, key purchase and chat. Over Tor it sees a Tor exit (tested on the H200 on 2026-12-21; some Tor requests timed out, the deposit was made without Tor, and the H200's own onion services are not in its manifest yet). | Not attested. Phala's gateway is outside the VM. |
| Time and size of each request | Phala's gateway and anyone else on the network path, from the encrypted traffic. Inside the VM, `keyd` writes the exact request and response bytes of every request (`internal/keyd/logging.go:28-39`). | The row below says who can read that line. |
| Model and cost of each request | The same `keyd` line. The model name travels inside TLS. The list of models is public (`/v1/models`), and this deployment serves one. | The line stays in the VM while `public_logs` is `false` in the published app-compose file, whose hash `lunar-verify` pins ([PHALA.md](PHALA.md#publish-the-releases-identity-operator)). A later deployment under the same app id with public logs on would show anyone up to 30 MB of earlier lines per container ([PHALA.md](PHALA.md#container-logs-never-in-production)). Count time, model, size, cost and the key grouping as visible to the operator. |
| Linked requests | Requests on one key, by [the rules above](#which-requests-are-linked-and-for-how-long). The link is in `keyd`'s log line, inside the VM. `serverd`'s ledger, also inside the VM, holds each key's hash, its issue and expiry times and its total usage, not the requests made on it (`third_party/zkapi/crates/zkapi-serverd/src/nullifier_store.rs:662-687`). | The reuse window is the client's own setting. The 300 seconds are in the measured compose (`deploy/phala/compose.yml:43`). |
| Chain | [As above](#what-the-chain-shows). The wallet's chain calls go to `edge` inside the VM and from there to a public RPC that the operator chose (`PUBLIC_RPC_URL`, `deploy/phala/compose.yml:88-96`). That RPC sees the funded address's balance queries and the signed deposit, coming from the VM's address and not the client's. | The RPC's address is an encrypted environment value and is not measured ([PHALA.md](PHALA.md#what-a-user-has-to-trust)). If the operator runs that RPC, the operator sees those calls. |

Two more facts belong to this shape.

- One vLLM server serves every user of the VM. Prefix caching is off in the
  measured compose, so that one user cannot time what another one sent
  (`deploy/phala/compose.yml:265-268,286`). Timing that depends on how busy the
  server is remains. We have not measured it.
- What a prompt says can identify its writer. Lunar Proxy's optional rewriter
  runs on the user's machine and blurs writing style; it does not remove names
  or details, and the gateway does not change prompts.

### `keyd` in front of a provider's load balancer, no confidential VM

**Status: not built.** It needs the payment side running on a public chain
outside Phala. Today the Linux scripts only start a private Anvil chain
(`scripts/chain-up.sh:42-45,162`), and the Sepolia services only start inside a
dstack VM (`deploy/docker/sidecar.sh:147-153`). The local prototype shows this
shape's visibility on a test chain.

In this shape a provider runs `keyd` on an ordinary machine and points
`upstream_base` at its own balancer. The payment is kept: the proof names no
deposit, and `keyd` caps what a key can spend. What is lost is more than the
confidentiality of prompts.

| | who sees it | checkable, or a promise |
|---|---|---|
| Prompts and answers | The operator: its TLS front, `keyd`, the balancer and every model server behind it. | Nothing to check. rc5's encrypted chat does not change this: `keyd` opens the envelope before it forwards (`internal/keyd/proxy.go:189-194`), and without a TEE nothing binds its key. |
| Client's IP address | The operator, on every connection, because the operator ends TLS. It is hidden only when the user comes over Tor. | A promise not to record it. `edge` writes no addresses (`cmd/edge/main.go:17-19,189-209`), but nobody can check which binary runs. |
| Time, size, model and cost of each request | The operator, from `keyd`'s line for every request. The balancer and the model servers see time, size and model. | A promise about who reads and keeps those logs. |
| Linked requests | Requests on one key, by [the rules above](#which-requests-are-linked-and-for-how-long). The operator can also link across keys by content and, without Tor, by IP address. | The reuse window is the client's own setting. The 300 seconds are the operator's. |
| Chain | [As above](#what-the-chain-shows). The operator's chain relay also sees the wallet's calls (first point below). | The chain is public. What the relay keeps is a promise. |

- **The chain relay sees the wallet.** The manifest's `rpc_url` is the
  operator's `edge`, which relays a fixed list of JSON-RPC methods
  (`cmd/edge/rpc.go:25-47`) and parses every call to check its method
  (`cmd/edge/rpc.go:107-126`). Through it the wallet sends the funded address's
  balance and nonce queries and the signed deposit transaction
  (`third_party/zkapi/zkapi-clientd/internal/zkapi/address_funding.go:101,810,934,1101`,
  all sent to the manifest's RPC at line 707). The deposit becomes public
  anyway. What the operator gains is the tie between a funded address and a
  client's IP address before the deposit is mined, and the times at which the
  wallet polls. `edge` records none of this, which outside a VM is a promise. An
  escape can go through the user's own RPC with `--exit-rpc-url`
  (`third_party/zkapi/zkapi-clientd/internal/zkapi/funding.go:57-71`).
- **Without Tor, the proof does not hide the payer from the operator.** The IP
  address that polled a funded address's balance is normally the one that then
  buys keys and sends chats, so the operator can connect requests to a deposit
  without the proof's help.
- **Every no-logging property becomes a promise.** `keyd`'s log helpers accept no
  request or response body (`internal/keyd/logging.go:21-25`), `keyd` stores
  only key hashes (`internal/keyd/store.go:24-27`), `edge` has no access log,
  and the reference compose starts vLLM with request logging off
  (`deploy/phala/compose.yml:287-288`). In the whole box these are properties of
  measured code. Here nobody can check which binaries run or what stands in
  front of them, and the provider's balancer and model servers keep their own
  logs, about which this repository says nothing.
- **Metering becomes the operator's word.** An honest `serverd` already charges
  a key's whole budget when its usage cannot be read
  (`third_party/zkapi/crates/zkapi-serverd/src/processor_v2.rs:3053-3074`). A
  dishonest operator can do that for every key. The protocol bounds the loss by
  the budget the proof authorized for that key (line 2992 of the same file),
  about $1 at tier 1 ([USING.md](USING.md#what-you-can-be-charged)). We have not
  checked what the wallet itself refuses to accept.
- **A shared prefix cache can show prompt prefixes to other tenants.** `keyd`
  reaches the provider with one credential (`internal/keyd/proxy.go:240-242`),
  so the provider's fleet sees all gateway users as one customer, on model
  servers that its other customers may share. If that fleet has prefix caching on
  and no cache salt per key, the time to the first token tells another gateway
  user whether a guessed prefix was sent recently, and, unless the provider
  salts per customer already, tells the provider's other customers too. `keyd`
  cannot turn the provider's cache off and sends no salt today. See
  [Sticky sessions and prompt caches](#sticky-sessions-and-prompt-caches).
- **`lunar-verify` shows no TEE here.** With mock evidence it prints
  `MOCK-VERIFIED (NOT A TEE)` (`internal/attest/verify.go:24`), which shows only
  that the endpoint holds a pinned key.

### Adapter onto a provider's key system, `keyd` not in the path

**Status: not built.** It needs the same payment side as the shape above, and an
adapter that answers the key calls `serverd` makes (create with a limit and an
expiry, read usage, disable, delete, list:
`third_party/zkapi/crates/zkapi-serverd/src/openrouter.rs:91-363`) on top of the
provider's own key system. [ISSUER-CONTRACT.md](ISSUER-CONTRACT.md) is where
that contract is being written down.

In this shape the user's client sends prompts straight to the provider's API,
with the key as its bearer token
(`third_party/zkapi/zkapi-clientd/internal/zkapi/client.go:553-560`). The key
comes with that address, which the client requires to be the one in the manifest
(`client.go:840`).

| | who sees it | checkable, or a promise |
|---|---|---|
| Prompts and answers | The provider's API front and everything behind it, as for any of its customers. | Nothing to check. |
| Client's IP address | The provider's API front on chats. The payment side's operator on key purchases and chain calls. Hidden only over Tor; whether a given provider accepts connections from Tor exits was not checked. | A promise. |
| Time, size, model and cost of each request | The provider, in its own request log and in its key system's usage record. `serverd` learns the cost of each key when it reads the usage. | The provider's logging policy. Not inventoried (below). |
| Linked requests | Requests on one key, by [the rules above](#which-requests-are-linked-and-for-how-long). The link is held in the provider's key system and logs. The provider can also link across keys by content and, without Tor, by IP address. | The reuse window is the client's own setting. Key lifetime is whatever the key system enforces. |
| Chain | [As above](#what-the-chain-shows), with the chain relay of the previous shape. | The chain is public. What the relay keeps is a promise. |

Everything lost in the previous shape is lost here too, and three things change.

- **The spending bound is whatever that key system enforces.** `serverd` sends a
  limit in dollars and an expiry and relies on the key system for both
  (`openrouter.rs:91-105`). `keyd` reserves the worst case before it forwards a
  request, so parallel requests cannot pass the limit together
  (`internal/keyd/meter.go:107-136`), and it forwards only the request fields it
  knows (`internal/keyd/proxy.go:21-33`). A key system that records spending
  after the answer can be overdrawn. `serverd` then charges the user no more
  than the key's budget, and the operator carries the rest
  (`third_party/zkapi/crates/zkapi-serverd/src/native_billing.rs:266-288`,
  `processor_v2.rs:3316-3329`). If the usage still cannot be read at the key's
  settlement deadline, the user is charged the key's whole budget
  (`processor_v2.rs:3053-3074`). The deadline is the key's expiry, plus 5
  seconds of grace, plus 14,400 seconds: 14,705 seconds after issue with the
  reference settings (`processor_v2.rs:1054-1059`,
  `deploy/local/stack.env:21-23`).
- **That system's per-request log applies.** Whatever it records for a key and a
  request, which may include prompts, client addresses and token counts, it
  records for these keys. We have not inventoried this for any specific product.
- **Nothing of `keyd`'s is in the path.** That means no log helper that cannot
  take a body, no store that keeps only key hashes, and no encrypted chat
  envelope.

### A confidential VM around the gateway only

**A gateway inside a confidential VM that forwards plaintext prompts to a model
outside it must never be called confidential.** `keyd` sends every chat to one
address from its configuration (`internal/keyd/config.go:49`,
`internal/keyd/server.go:47`), and nothing in `keyd` requires that address to be
inside the VM. In the reference compose it is `http://vllm:8000/v1`
(`deploy/phala/compose.yml:74`), a service of the same file. An operator can
deploy a compose that names an address outside the VM. The quote is still
genuine, and `lunar-verify` still prints `RESULT: VERIFIED` against that
operator's published compose hash. We read this from the checks below and did
not deploy such a compose.

`lunar-verify` prints nothing today that tells the two cases apart. Its checks
are the nonce, the manifest hash, the endpoint key, in rc5 the chat key, the
report data, the TCB status, the OS image and the compose hash
(`internal/attest/verify.go:106-147,249-354`). None of them reads where `keyd`
forwards. On success it prints "Checked the CPU quote, deployment pins and
endpoint binding. GPU attestation and model weights are unchecked."
(`cmd/lunar-verify/main.go:311`). The only way to tell today is to read the
published compose text yourself, and `upstream_base` alone does not settle it.
It must name a service of that compose, and that service's own definition must
be the model server: read its image and its command, as for `vllm` in the
reference compose (`deploy/phala/compose.yml:269-288`). A service of the compose
can itself relay to an address outside the VM. The reference compose has one:
`rpc` is nginx forwarding to `PUBLIC_RPC_URL`
(`deploy/phala/compose.yml:92-140`), and an operator can give a relay any name,
`vllm` included. What is inside that service's image is not checked by
`lunar-verify` either. The rc5 chat key does not help: `keyd` opens the
envelope and forwards the plain request (`internal/keyd/proxy.go:189-194,227`).

### The label for a gateway without a confidential VM

Proposed wording, which the owner has not approved yet:

> **Not confidential: this gateway's operator can read every prompt and every
> answer, and nothing it says about logging can be checked.**

The sentence belongs wherever such a gateway is described: its README or landing
page, the message that hands a user the manifest, and the first lines of its
docs. It also applies to a confidential VM around the gateway only. The local
prototype already says the same in its own words ("The operator can read
prompts", [OPERATING.md](OPERATING.md)), and its `lunar-verify` result is
`MOCK-VERIFIED (NOT A TEE)`.

## Sticky sessions and prompt caches

Sticky routing sends a conversation's next request to the model server that
already holds its earlier turns in its prefix cache, so that the server does not
compute them again. A provider's engineer will ask what the gateway does to
that. No routing value and no cache salt is built, and nothing here is measured.
What follows is what the code and vLLM's own documentation say.

**The provider's router keeps doing the stickiness.** `keyd` forwards every chat
to one address (`internal/keyd/config.go:49`), which can be the provider's
balancer, and does not pick a model server. Today it builds a new request for
that address with a content type, an accept header and its one upstream
credential (`internal/keyd/proxy.go:227-242`), so no header from the client
reaches the router. It also drops every body field it does not know
(`internal/keyd/proxy.go:21-33,50-63`): `cache_salt`, `prompt_cache_key` and
`session_id` are not on the list, and `user` is and goes through as the client
sent it. A router that matches on the text of the prompt therefore works
unchanged. A router that wants a session header or a session field gets none.

**`keyd` could hand the router one value per key.** The place is where the
upstream request is built, where the key's hash is in scope
(`internal/keyd/proxy.go:174,227-242`). No such header exists.

**What that value would group, and for how long.** It would group exactly the
requests that share a key, by
[the rules above](#which-requests-are-linked-and-for-how-long): with the default
settings the requests that start within 60 seconds of the key's issue, and never
more than the key's 300 seconds. Over Tor that is at most one conversation.
Without Tor it can be several chats and several local programs. The value does
not follow a conversation: a chat that continues after the window gets a new key
and so a new value, and a chat with more than a minute between turns would get a
new value at every turn. This is read from the client's code, not measured.

**Who would receive it.** The balancer, every model server the request reaches,
and their logs. Today only `keyd`'s log line holds that grouping. `serverd`'s
ledger holds each key's hash and total usage, not its requests. The value would
not create a new link. It would give the existing link to more machines. In the
whole box there is nothing outside to hand it to: TLS ends inside the VM and one
vLLM serves everyone.

**Why the reference deployment runs with prefix caching off.** Stickiness only
pays when the model server caches prefixes, and a prefix cache shared between
users is a timing channel. The compose says so above the vLLM service: "Prefix
caching is off: it is shared between users, and its timing tells one user what
another one sent" (`deploy/phala/compose.yml:265-268`), and passes
`--no-enable-prefix-caching` (line 286).

**A cache salt per key is the known mitigation, and vLLM does not call it
isolation.** vLLM at v0.35.0, the tag of the pinned image
(`deploy/phala/compose.yml:271`), accepts a `cache_salt` field on chat requests.
Its security guide says: "The salt is mixed into the hash of the first KV cache
block, so only requests carrying the same salt can share cached prefix blocks."
`keyd` would have to set the field itself, because it drops it when a client
sends it. The same guide also says: "Options such as `cache_salt` reduce
specific cross-tenant risks, but they are not an isolation boundary", and
"Requests from different callers are scheduled together and share the same
caches." It asks that the salt be treated as a secret, because whoever obtains a
tenant's salt "can still mount the timing attack against that tenant". A salt
that is also sent as the routing value is known to everything that logs that
value. (Source: `docs/usage/security.md` in vLLM at tag v0.35.0. We read the
source and the guide at that tag. We did not inspect the pinned image.)

**A routing value must never be built without the salt toward a shared model
server.** The value only pays when prefix caching is on, and prefix caching on a
server that other users share, without a salt, is the channel the reference
deployment turns off.

**None of this is built or measured.** `keyd` has no routing header and sets no
salt. We have not run vLLM with a salt, have not measured cache hits or the
timing channel with or without one, and have not checked what other model
servers offer in its place.
