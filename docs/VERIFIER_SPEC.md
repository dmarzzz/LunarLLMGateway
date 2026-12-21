# Historical research on zkAPI verifier options

This study predates the direct issuer implementation. For the current request path, see [DESIGN.md](../DESIGN.md).

Date: 2026-12-17. This was read-only research. Sources:

- `ethereum/zkapi` at `cb8c379` (orbital-one `~/zkapi`). Paths below are relative to the repo root.
- `OpenAnonymity/oa-verifier` at `dc4f964` and `OpenAnonymity/oa-station-reference` at `e3fdbe9`. Both are public; they were cloned to orbital-one `/tmp/oa-ref/`.
- The OA **org** backend is closed source. Anything about it comes from what the zkAPI clients send and accept, and is marked *(inferred)*.

Goal: a fully self-hosted deployment. That means our own vault (anvil, then Sepolia), our own zkapi-serverd, indexer and challenger, and our own inference: vLLM behind a key-management front end that speaks the OpenRouter API.

---

## 0. Answer in one paragraph

We *can* run our own "OA verifier". The client side needs no compiled-in change to accept it: the companion takes `--oa-verifier-url`, and clientd takes `verifier_url` in its config. The one compiled-in station key matters only for the fallback when the verifier is down.

The real OA verifier, however, is welded to openrouter.ai. Its URLs are compiled constants, and stations register by handing over their OpenRouter browser cookies. So "our own verifier" would be a new ~200-line service that checks *our own* signatures against *our own* key front end. In a deployment where we are the server, the station, the org, the verifier and the provider, that check is circular: it attests nothing a user could not already assume about us.

Whichever option we pick, clientd needs patches, because the deployment manifest, the network list and the inference origin are compiled in. Given that, the smaller and more honest route is **Option B**:

1. Make the OA-key requirement a per-deployment setting in the manifest.
2. Run serverd in direct mode (`--openrouter-api-base` pointed at our key front end).
3. Leave the verifier out.

Recommendation: **B**. Section 4 gives the patch list.

---

## 1. What the OA verifier check protects (threat model)

### 1.1 What the code actually checks

There are four places in the code where the check happens.

**Companion, lease intake.** `parse_direct_openrouter_lease` (`crates/zkapi-companion/src/service.rs:2822-2900`):

- It checks the lease id, the native quote and the spending cap against the request's proof bound (`:2835-2846`).
- It checks the inference origin against the client-pinned origin (`:2852-2858`).
- It then branches on `key_source`:
  - `"openrouter"` (a direct key from serverd) is refused when `require_oa_org_key_source` is set (`:2860-2861`, `enforce_required_key_source` at `:740-747`).
  - `"oa_org"` must carry `verification` evidence (`:2869-2876`).

**Companion, verification.** `verify_oa_key_with_trust` (`service.rs:2910-3038`):

1. The evidence's `verifier_url` must equal the configured `--oa-verifier-url` (`:2917-2922`).
2. The evidence is checked for shape only (`validate_oa_key_evidence`, `:546-576`): non-empty station id, both signatures present and at most 4096 chars, and `key_valid_till` within 60 s of the lease expiry. **The companion never verifies the station or org signatures itself on the online path.**
3. It POSTs `{station_id, api_key, key_valid_till, station_signature, org_signature}` to `{verifier}/submit_key` over a fresh connection (`:2935-2946`).
4. It accepts only HTTP 2xx with `status == "verified"`, the same `station_id`, and `key_hash == sha256(api_key)` as lowercase hex, either the first 16 chars or the full 64 (`oa_verifier_binds_key`, `:137-153`; acceptance at `:2997-3010`).
5. "Banned" answers put the station on a ban list held in memory (`:2989-2995`).

**Companion, outage fallback.** If the verifier is unreachable (refused, unreachable or timeout; never a TLS error, `oa_transport_unavailable` `:585-623`), the companion accepts the key as `verified:false, detail:"trusted_station_fallback"` only if all of these hold:

- the configured verifier *and* the evidence verifier both equal `https://verifier2.openanonymity.ai`;
- `station_id == "oa-station"`;
- the station signature verifies under the compiled-in Ed25519 key `20019ebb…d097`.

The fallback is in `oa_verifier_outage` (`:682-723`) and the trust anchor in `crates/zkapi-companion/src/oa_station_trust.rs:11-15, 33-62`.

**clientd.**

- It refuses a companion that does not report `require_oa_org_key_source: true` (`zkapi-clientd/internal/zkapi/client.go:382, 400`).
- It starts the companion with `--require-oa-org-key-source` and `ZKAPI_REQUIRE_OA_ORG_KEY_SOURCE=true` (`companion.go:106, 125`).
- It accepts a lease only when `status=="verified"`, or when `status=="verifier-unavailable"` with detail `trusted_station_fallback` (`usableVerification`, `client.go:844-854`; used in `acceptLease`, `client.go:752-756`).

**Verifier server.** `handleSubmitKey` (`oa-verifier/internal/server/handlers.go:536-…`):

1. It looks up the station's registered Ed25519 key.
2. It verifies the station signature over `"{station_id}|{api_key}|{key_valid_till}"`.
3. It fetches the org public key from `{STATION_REGISTRY_URL}/api/public_key` and verifies the org signature over `"{station_id}|{api_key}|{key_valid_till}|{station_signature}"`.
4. It calls `GET https://openrouter.ai/api/v1/keys/{sha256(api_key)}` with the station's provisioning key, which is an OpenRouter management key the verifier obtained at registration (`openrouter/api.go:667`):
   - 200 means the key is owned: answer `verified`.
   - "API key not found" means it is not owned: ban the station.
5. Separately and on a schedule, it checks the station's OpenRouter account privacy toggles (logging and training must be off) through OpenRouter's private frontend API with the operator's cookies (`oa-verifier/internal/config/config.go:21-40`, `openrouter/api.go:24-30`).

### 1.2 So what is it about?

**It is about where the key came from and the provider-side policy on that key.** It is not about whether payments can be linked, and it is not about overcharging. The verifier answers one question: "Is this provider key a child of a registered station's OpenRouter account, co-signed by the OA org, where that account has prompt logging and training turned off?"

Here is what a malicious zkAPI server could do without the check, and what actually stops each attack:

| Attack by a malicious serverd | Stopped by the verifier? | What actually stops it |
|---|---|---|
| Hand out a key from **its own OpenRouter account with input/output logging on**, then read prompts in the OpenRouter activity log, joined to the per-lease metadata it holds (`client_request_id`, time, quote) | **Yes. This is the main thing it protects.** Toggle checks plus ownership checks also rule out a "shadow account" | Nothing else in zkAPI |
| Hand out a key from a "good" station's account while actually using another account | Yes: the ownership check against the registered account | none |
| Point the user at a **logging inference endpoint** (another base URL) | No | The client pins the origin: companion `service.rs:2852-2858`, clientd `client.go:755` (`BaseURL == InferenceBaseURL`), tickets `tickets.rs:307` |
| **Overcharge** | No. The usage signatures from OA (`key_usage`) are only checked for format by serverd (`oa_org.rs:482-560`, `is_hex_signature`) and are never checked by the client | The proof's solvency bound. The companion requires `spending_limit_usd == bound` (`service.rs:2835-2846`). serverd clamps the charge to the bound (`processor_v2.rs:3184`). The vault's exit and concession rules also apply. |
| **Link the payer (note or deposit) to a request** | No | The zero-knowledge request proof (nullifier, rerandomized state). The verifier is not involved. |
| Learn the key | No: serverd **always** sees the key. In OA mode the org returns it to serverd, which forwards it in the lease (`oa_org.rs:26-42`, `processor_v2.rs:1418-1500`) | none |
| Reuse one key across users to link them *(inferred)* | No | clientd only refuses keys *it* has used before (`client.go:757-770`) |

### 1.3 Does it matter for OUR deployment? (honest answer)

In our deployment, serverd, station, org, verifier and provider are all one operator: us. The verifier's check would reduce to "our key front end says this key is ours, and our org and station keys signed it". Every input to that check is controlled by the party the check exists to constrain. And vLLM sees prompts in plaintext by construction. There is no provider-account toggle that an outside party could read as evidence.

**Kept regardless of the verifier:**

- a deposit identity cannot be linked to individual requests (the ZK proof);
- each request has a hard spending cap;
- the user's own exit and escape from the vault;
- the inference origin is pinned on the client;
- IP privacy, if the user runs clientd through Tor or ShadeNet.

**Given up compared with the OA stack:** the *separation of duties* between the party that maps request to key (serverd) and the party that can see prompts (the provider account). With us as both, we can join lease metadata to prompt content. One lease is one key, a 300 s TTL by default, one conversation in ShadeNet mode. Linking across leases still needs content, timing or network correlation. Users must trust us not to log prompts, exactly as with any single hosted inference API.

Making a verifier meaningful here would take a *different* design: the key front end and vLLM run in a TEE with attested no-logging code, and the verifier checks that attestation (the oa-verifier SEV-SNP pattern, applied to the provider). That is out of scope, and nothing in zkAPI's current protocol would carry it.

---

## 2. Interfaces a replacement must implement (stock-protocol compatibility)

All signatures in this section are **Ed25519 (RFC 8032, no prehash)** over the **UTF-8 bytes** of the message string. Signatures are 64 bytes as **lowercase or uppercase hex, 128 chars**. Public keys are 32 bytes, hex, 64 chars. Sources: verifier `server.go:383-395`, station `request_key.py:113-115`, companion `oa_station_trust.rs:47-61`, serverd `is_hex_signature` in `oa_org.rs`.

### 2.1 Verifier: called by the companion (and the browser SDK)

`POST {verifier_url}/submit_key`, `Content-Type: application/json`. Sent from `service.rs:2938-2946`; same body from `sdk/services/browserWalletRuntime.js:2895-2904`.

```json
{ "station_id": "str", "api_key": "str", "key_valid_till": 1734450000,
  "station_signature": "<128 hex>", "org_signature": "<128 hex>" }
```

**Answer for acceptance:** HTTP 2xx, a body that is a JSON object, at most 1 MiB:

```json
{ "status": "verified", "station_id": "<same>", "key_hash": "<sha256(api_key) lowercase hex, first 16 chars or all 64>" }
```

**Must not contain** any of the following (`oa_verifier_hard_failure` `:625-668`, `oa_verifier_banned` `:670-680`):

- `banned_station` that is truthy;
- `ownership_passed:false`;
- `error`, `detail` or `message` containing `invalid signature|signature mismatch|expired|invalid key|privacy|logging|training|banned|ownership…mismatch/failed`.

**Ban:** `{"status":"banned"}` or a truthy `banned_station`. The companion then caches a ban on that `station_id` for the life of the process.

**Messages the real verifier checks.** The companion does not need these, but a compatible verifier should check them:

- station: `"{station_id}|{api_key}|{key_valid_till}"`, signed by the station key registered with the verifier (`handlers.go` in `handleSubmitKey`);
- org: `"{station_id}|{api_key}|{key_valid_till}|{station_signature_hex}"`, signed by the org key from `GET {STATION_REGISTRY_URL}/api/public_key`, which returns `{"public_key":"<64 hex>","algorithm":"…"}` (`openrouter/api.go:739-790`).

**Other verifier endpoints** (`/broadcast`, `/attestation`, `/register`, `/station/{pk}`, `/banned-stations`) are **not called** by clientd or the companion (checked by grep). The oa-chat browser app uses them *(inferred from the oa-chat file list)*; we do not need them.

**Transport constraints:**

- clientd requires `verifier_url` to be an HTTPS origin with no path (`internal/config/config.go:218-222`, `internal/zkapi/companion.go:97-100`).
- The companion also accepts `http://127.0.0.1:` or `http://localhost:` (`service.rs:731-738`).
- Each check runs on a fresh client with a 5 s timeout, through the clientd CONNECT proxy.

### 2.2 OA org issuer: called by serverd (`crates/zkapi-serverd/src/oa_org.rs`)

Selected with `zkapi serverd --oa-org-url URL` plus `ZKAPI_OA_ORG_SHARED_SECRET` (`crates/zkapi-cli/src/main.rs:77-79`; `routes.rs:585`). Auth is `Authorization: Bearer <shared_secret>`. The URL must be HTTPS or loopback HTTP (`oa_org.rs:124-141`). Timeout 35 s, no redirects.

**`POST {org}/api/zkapi/request_key`** (`oa_org.rs:155-216`)

Request:

```json
{ "client_request_id": "zkapi-v2-<keccak256('zkapi:oa-org-request:v1\\0' || binding) hex>",
  "credit_limit": 1.0, "credit_limit_credits": 1000000, "duration_minutes": 5 }
```

- `client_request_id` is built at `processor_v2.rs:1137-1143`.
- `credit_limit` is in USD as a float; `credit_limit_credits` is micro-USD.
- `duration_minutes` is the lease TTL divided by 60; the TTL must be a whole number of minutes.

Response 200 (`OaOrgKeyResponse` `:84-100`; checked in `validate_response` `:444-480`):

```json
{ "source": "oa_org", "replayed": false, "key": "sk-…", "key_hash": "<provider key hash>",
  "credit_limit": 1.0, "duration_minutes": 5, "expires_at_unix": 1734450300,
  "station_id": "…", "station_recently_attested": true,
  "station_signature": "<128 hex>", "org_signature": "<128 hex>",
  "verifier_url": "https://…", "openrouter_api_base": "https://…/api/v1" }
```

Rules for the response:

- `credit_limit` must equal the request within 1e-9 relative error.
- `duration_minutes` must be equal to the request.
- `expires_at_unix` must be within ±30 s of now+TTL; with `replayed:true` it only has to be in the future and at most now+TTL+30.
- `verifier_url` and `openrouter_api_base` must be HTTPS or loopback.
- Both signatures must be exactly 128 hex characters.
- `key_hash` is what serverd later sends to `key_usage`. For OpenRouter it is the account's key hash, which is `sha256(key)` hex *(inferred: the verifier looks the key up as `/keys/{sha256}`)*.

Errors:

- `400 {"detail":"credit_limit exceeds zkAPI policy" | "credit_limit_credits exceeds zkAPI policy" | "duration_minutes exceeds zkAPI policy"}` is treated as a *definitive* refusal: nothing was issued (`:566-583`).
- `429` with `Retry-After` and an optional `reason` (`minute_request_limit`, `hourly_issuance_budget`) is a rate limit.
- Anything else is uncertain and gets retried or recovered.

**`POST {org}/api/zkapi/key_usage`** (`oa_org.rs:218-270`)

Request:

```json
{ "client_request_id": "…", "key_hash": "…", "credit_limit": 1.0,
  "credit_limit_credits": 1000000, "duration_minutes": 5, "expires_at_unix": 1734450330 }
```

Response 200 (`OaOrgUsageResponse` `:103-119`; checked in `validate_usage_response` `:482-560`):

```json
{ "source": "oa_org", "version": 1, "status": "pending" | "finalized",
  "client_request_id": "<same>", "station_request_id": "<64 hex>", "key_hash": "<same>",
  "retry_after_seconds": 5,
  "usage_credits": 123456, "credit_limit_credits": 1000000,
  "expires_at_unix": 1734450300, "closed_at_unix": 1734450290, "finalized_at_unix": 1734450400,
  "station_id": "…", "station_signature": "<128 hex>", "org_signature": "<128 hex>" }
```

- `pending` needs only the common fields.
- `finalized` needs all fields, with `credit_limit_credits` equal to the issued value, `min_exp ≤ expires_at ≤ max_exp`, and `closed_at ≤ expires_at ≤ … ≤ finalized_at`.
- `usage_credits` is in micro-USD. Usage above the limit is accepted and then clamped (`processor_v2.rs:3184-3190`).
- **What these two usage signatures sign is defined by the closed org *(unknown)*.** zkAPI only stores them in the settlement record (`processor_v2.rs:3198-3208`) and never checks them.

**Station (OA reference, for completeness).** The org calls the station's `/api/request_key`. The station mints a key with `POST https://openrouter.ai/api/v1/keys {name, limit}` and signs `"{station_id}|{api_key}|{expires_at_unix}"` (`oa-station-reference/station/api/ephemeral_keys/request_key.py:84-128`). The org then adds `org_signature` *(inferred: it is the outer message the verifier checks)*.

### 2.3 Model policy: called by clientd (in **both** options)

Base: `deployment.privacy_mode.issuer_url` from the embedded manifest (`internal/zkapi/model_budget.go:45-50`). The requests are public GETs, `Accept: application/json`, at most 2 MiB, through the relay transport.

- **`GET {issuer}/chat/model-tickets`** returns `{"<model_id>": <tier>, …}`, which must be non-empty. Tiers map to request budgets (`model_budget.go:16-31`):

  | Tier | Budget |
  |---|---|
  | 1, 2 | $1 |
  | 3, 8 | $2 |
  | 5 | $3 |
  | 25 | $4.50 |
  | 100 | $6 |

  Any other tier means the model is blocked. The companion accepts only these budgets on `/oa/v1/lease` (`service.rs:1161-1163`).

- **`GET {issuer}/chat/pinned-models`** returns `{"disabled_models": []}`. The array must be present and not null (`model_budget.go:119-136`).

- **`GET {inference_base}/models`** returns `{"data":[{"id":"…"}, …]}`, non-empty, at most 16 MiB (`model_budget.go:215-262`). A model that is in this catalog but not in `model-tickets` gets $1, or $2 if its name contains `opus` or `image` (`:186-192`).

- **Inference:** `POST {inference_base}/chat/completions` with `Authorization: Bearer <lease key>`, OpenAI-compatible (`client.go:527, 581`; `delegate.go:83`).

### 2.4 Key front end: called by serverd in direct mode (Option B)

`zkapi serverd --openrouter-api-base https://keys.ours/api` plus `--openrouter-management-key` or `ZKAPI_OPENROUTER_MANAGEMENT_KEY` (`zkapi-cli/src/main.rs:71-76`). The OpenRouter Management Keys API shape, as used by `crates/zkapi-serverd/src/openrouter.rs`:

| Call | Request | Response must contain |
|---|---|---|
| `POST {base}/v1/keys` | `{"name","limit":USD,"expires_at":"<ISO8601>","include_byok_in_limit":true}` | `{"key":"…","data":{"hash","limit"(== requested),"expires_at"(== requested),"include_byok_in_limit":true}}`. On a mismatch serverd deletes the key (`:91-155`) |
| `GET {base}/v1/keys/{hash}` | none | `{"data":{"usage":USD,"byok_usage":USD}}`. Both finite and ≥ 0; usage is the sum (`:156-204`) |
| `PATCH {base}/v1/keys/{hash}` | `{"disabled":true}` | 2xx (`:206-…`) |
| `DELETE {base}/v1/keys/{hash}` | none | 2xx |
| `GET {base}/v1/keys?offset=N` | none | `{"data":[{hash,name,…}]}` for retirement by name (`:317-340` region) |

serverd reports the inference base to the client as `{base}/v1` (`openrouter.rs:79-81`, `processor_v2.rs:1429-1434`). So vLLM has to answer at `https://keys.ours/api/v1/chat/completions` and `/v1/models`, enforce each child key's `limit` and `expires_at`, and report its `usage` in USD.

### 2.5 serverd endpoints the companion reads

The companion reads only serverd's own endpoints: `{protocol_server_url}/health` and `/v1/attestation` (`service.rs:3912-3925`), plus the native quote. All of these are ours already; no OA dependency.

---

## 3. Configuration knobs

| Item | clientd (Go) | companion / walletd (Rust) | serverd |
|---|---|---|---|
| **Verifier URL** | Runtime: `verifier_url` in the config file, or `init --verifier-url` (`cmd/zkapi-clientd/main.go:232-248`). HTTPS origin only (`config.go:218`). Defaults compiled in (`config.go:27-41`). The interactive network prompt resets it (`start.go:299`) | Runtime: `--oa-verifier-url` / `ZKAPI_OA_VERIFIER_URL` (`main.rs:35-41`) | Comes from the org response (`verifier_url`) |
| **Station trust key (fallback)** | n/a | **Compiled in**: `oa_station_trust.rs:11-15`. Production always passes `TRUSTED_STATION` (`service.rs:2904`) | n/a |
| **Require OA key source** | **Compiled in, forced on**: `companion.go:106` (flag), `:125` (env), checked again at `client.go:400` | Runtime: `--require-oa-org-key-source` / env (`main.rs:49-51`). `/oa/v1/lease` **refuses unless it is set** (`service.rs:1153-1159`). Tickets mode hard-requires `oa_org` (`tickets.rs:295, 363`) | n/a |
| **Org / issuer URL** | **Compiled in** via the embedded manifest `privacy_mode.issuer_url` (`deployments.go:300-303`, `model_budget.go:50`). `org_url` in the config is legacy and unused (`config.go:93`) | not used | Runtime: `--oa-org-url` + `ZKAPI_OA_ORG_SHARED_SECRET` |
| **Inference base** | **Compiled in in practice**: `zkapi.Config.InferenceBaseURL` exists (`client.go:41`) but `cmd/zkapi-clientd/main.go:284` never sets it, so it is always `https://openrouter.ai/api/v1` (`client.go:30, 239-246`). HTTPS only | Runtime: `--openrouter-inference-base` (`main.rs:42-48`); clientd passes its own value (`companion.go:106`) | Direct mode: `--openrouter-api-base` (+`/v1`). OA mode: the org's `openrouter_api_base` |
| **Deployment manifest** | **Compiled in**: `//go:embed deployments/*.json` (`deployments.go:34`), chosen by network name (`pinnedDeployment` `:393-409`). Networks are only `mainnet`/`sepolia` (`client.go:270-279`, `config.go:240`). Saved byte-for-byte per state dir and never rebound (`writeDeploymentManifest` `:500-543`) | Runtime: `client --deployment PATH|URL` (`main.rs:66-69`); clientd writes the embedded bytes to `state/…/deployment-manifest.json` and passes that path | Runtime: `--deployment` trusted manifest (from `scripts/deployment-profile.mjs`, default `--format trusted`) |
| **Chain id** | Compiled in: `ChainID()` (`client.go:270`) checked against the manifest (`deployments.go:416-418`) | `OA_ZKAPI_CHAIN_ID` env must equal `manifest.chain_id` (`main.rs:448-453`); clientd sets it (`companion.go:124-125`) | `--chain-id` |
| **RPC, indexer, server URLs** | From the manifest; **HTTPS only** (`canonicalEndpoint`, `deployments.go:472-496`, applied at `:446-450`) | From the manifest | flags |
| **Model tiers** | Compiled in: `modelBudget` (`model_budget.go:16-31`) | Compiled in: `service.rs:1161-1163` | n/a |

### Minimal patches for compiled-in items

- **P1. Custom deployment: `--deployment-manifest PATH` (clientd).**
  - Add a field `ZKAPI.DeploymentManifest string` to `internal/config/config.go:58-79` and an `init`/`start` flag.
  - In `pinnedDeployment` (`deployments.go:393-409`), when the path is set, read the file instead of `packagedDeployments`.
  - Make `ChainID` (`client.go:270-279`) return `identity.ChainID` for network `custom`. Allow `custom` in `config.go:240` and give it a verifier default in `config.go:32-41`.
  - `parseDeploymentIdentity` (`deployments.go:411-418`) should compare against the manifest's own `chain_id` for `custom`.
  - `writeDeploymentManifest` already pins the bytes per deployment id, so a changed file is refused rather than silently adopted. Keep that behaviour.
  - Zero-patch shortcut for the first prototype: overwrite `internal/zkapi/deployments/sepolia.json` in our fork and rebuild. Run anvil with `--chain-id 11155111` so `ChainID("sepolia")` matches.
- **P2. Inference base from the manifest (clientd).**
  - Add `OpenRouterInferenceBase string \`json:"openrouter_inference_base"\`` to the `Privacy` struct (`deployments.go:300-303`). The field already exists in the JSON (`sepolia.json` `privacy_mode.openrouter_inference_base`).
  - In `zkapi.New` (`client.go:239`), default `InferenceBaseURL` to it instead of the compiled constant. Also apply this in `CompanionCommand` (`companion.go:42-44`).
- **P3. Loopback HTTP for anvil (clientd).** Optional; the alternative is TLS on localhost. Let `canonicalEndpoint` (`deployments.go:472`) accept `http://127.0.0.1:*` for `custom` only, matching Rust's `is_secure_or_loopback_url` (`service.rs:731`). Apply the same to `config.go:218` and `client.go:243` if the verifier or inference run locally.
- **P4. Station trust anchor configurable (companion).** Needed only in Option A, and only if we want the outage fallback. Make `TRUSTED_STATION` a runtime value: `--oa-station-id`, `--oa-station-pubkey`, defaulting to the OA constant (`oa_station_trust.rs:11-15`; pass it at `service.rs:2904`). Without this patch, our verifier is simply fail-closed during outages, which is fine.
- **P5. OA requirement per deployment (Option B).** See §4.

---

## 4. Options compared

### Option A: our own OA-compatible verifier and issuer, patch only the trust anchors and URLs

To build:

1. An **org service** with `/api/zkapi/request_key`, `/api/zkapi/key_usage` (§2.2) and `/api/public_key`. It mints keys at our key front end, signs as station and as org (two Ed25519 keys), and reports usage.
2. A **verifier** `/submit_key` (§2.1). It checks the station and org signatures, then checks ownership with `GET {front}/api/v1/keys/{sha256(key)}` using our management key.
3. The **model-policy** endpoints (§2.3).
4. The key front end (§2.4) anyway, because the org has to mint keys somewhere.

Forking `oa-verifier` does not help much. Its provider is compiled constants (`internal/config/config.go:21-24`), registration is cookie-driven against the private OpenRouter frontend (`openrouter/api.go:24-30, 320-600`), and the TEE and ACME code is Azure-specific. Writing it fresh is about 200 lines.

Client patches: P1 and P2 (and P3 for anvil), plus optionally P4. serverd runs unchanged with `--oa-org-url`.

Size: three new services or endpoint groups (~500-800 LOC *(estimate)*) plus about 40 LOC of client patches. Tickets mode keeps working, since it needs `oa_org` (`tickets.rs:295`; serverd `config.rs:359-365`).

Guarantees kept: the wire protocol is byte-for-byte the stock OA path. But the verifier checks us against us (§1.3), so **no real guarantee is added**. It would also show users "verified", which overstates what was checked.

### Option B: drop `--require-oa-org-key-source` for our deployment; serverd in direct mode against our key front end

Patches (all small):

1. **Manifest-driven policy.** Treat `privacy_mode.ephemeral_key_source` (already in the manifest JSON, `sepolia.json`) as the switch: `"oa_org"` keeps today's behaviour, `"direct"` turns it off. Parse it in `deployments.go:300-303`.
2. **clientd `companion.go:106`:** add `--require-oa-org-key-source` only when the source is `oa_org`. **`:125`:** set `ZKAPI_REQUIRE_OA_ORG_KEY_SOURCE` to match.
3. **clientd `client.go:400`:** replace `!result.RequireOA` with `result.RequireOA != (deployment.Privacy.EphemeralKeySource == "oa_org")`.
4. **companion `service.rs:1153-1159`:** `oa_bridge_lease` should require only `request_mode == DirectOpenrouter`, not `require_oa_org_key_source`. Direct leases already come back `verified:true` with no detail (`:2860-2867`, `:1176-1178`), which `usableVerification` accepts (`client.go:845-847`).
5. *(Recommended, for honesty)* For direct leases, report `verification_status:"operator-issued"` instead of `"verified"`, and accept that status in `usableVerification` only when the deployment is `direct`.
6. P1 and P2 (and P3 for anvil), shared with A.
7. Our deployment uses metered billing only. Tickets mode needs `oa_org`.

serverd runs unchanged: `--openrouter-api-base https://keys.<ours>/api --openrouter-management-key …`.

Size: about 15-25 changed lines for the policy switch plus about 40 for P1/P2. **No new services beyond what we need anyway**: the key front end and the two model-policy GETs, which can be static JSON.

Guarantees kept: everything that holds for our deployment (§1.3): ZK unlinkability, the spending cap and clamp, exits, the pinned inference origin. Because the policy comes from the manifest, the anti-downgrade protection is preserved for OA deployments: a malicious server on *their* network still cannot downgrade users to direct keys, and our network does not pretend to have a verifier.

### Verdict

| | A | B |
|---|---|---|
| New code | ~500-800 LOC across 3 services + ~40 LOC client | ~60 LOC client/companion |
| Real guarantee added for our users | none (circular) | none lost that A would have provided |
| Wire parity with OA | full (incl. tickets) | direct-key path, which already exists in serverd |
| UI honesty | shows "verified" for a self-attestation | can say "operator-issued" |
| Upstreamable | low | good: a deployment-scoped policy flag |

**Recommend B.** Keep A's design on file only for a future in which the key issuer is a *separate* party from serverd (for example, a TEE-attested key front end). In that case a verifier separate from serverd starts to mean something again, and the same §2.1/§2.2 interfaces apply.

---

## 5. Deployment manifest for a custom network

Generator: `scripts/deployment-profile.mjs --finalized <expected-codehashes.mjs --finalize output> --deployment-id … --protocol-server-url … --indexer-url … --rpc-url … --verifier-url … [--inference-base …] [--fresh-slot-gas N] --format clientd --base <template> --out …`. See the header at `:1-35`. `--format trusted` gives serverd and challenged their manifest. Note that for `clientd` the generator keeps the base `privacy_mode` and replaces only `verifier_url` (`:146`), so set `issuer_url` and `openrouter_inference_base` in the base file.

### 5.1 Fields clientd parses and checks (`deploymentIdentity`, `deployments.go:262-305`; `parseDeploymentIdentity` `:411-470`)

| Field | Required value / check |
|---|---|
| `deployment_status` | `"deployed"` (or absent). `"not_deployed"` is a placeholder and is refused for use |
| `deployment_id` | non-empty and unique per vault. A new vault needs a new id, because a saved manifest is never rebound |
| `chain_id` | must equal `ChainID(network)` (patch P1) |
| `contract_address`, `proof_adapter_address`, `poseidon_library_address` | 20-byte hex |
| `billing_asset` / `billing_unit` | must be `"native_eth"` / `"gwei"` |
| `rpc_url`, `indexer_url`, `protocol_server_url` | HTTPS (P3 for loopback) |
| `note_ttl_seconds`, `challenge_period_seconds`, `max_pause_duration_seconds`, `settlement_window_seconds` | non-zero, and `max_pause ≥ 2 × challenge` |
| `vault_revision` / `exit_concession` / `leaf_bound_exit` / `clearance_ownership_proof` | must be `4` / `1` / `1` / `"required"` |
| `min_deposit_units` | 1 to `maxSafeNoteAmount` |
| `fresh_slot_gas` | 5,000 to 1,000,000 (22,100 on anvil or mainnet rules, 110,000 on Sepolia) |
| `deploy_block` | the vault's deploy block |
| `state_signing_key`, `clearance_signing_key` | `{x,y}` field elements as 0x hex (serverd's signer public keys) |
| `proof_setup` | `circuit_id` = `"zkapi-v2-concession-v2"`; `setup_id` non-empty; `request_vk_keccak256` and `withdrawal_vk_keccak256` are 32-byte hex; `request_proving_key_sha256`, `request_verifying_key_sha256`, `withdrawal_proving_key_sha256`, `withdrawal_verifying_key_sha256` are 64 hex |
| `deployment_evidence` | `vault_runtime_keccak256`, `adapter_runtime_keccak256`, `poseidon_runtime_keccak256` (32-byte hex); the gasless ones are optional |
| `gasless` | object or `null`. `null` hides `--fees payout` |
| `privacy_mode` | `issuer_url` (model policy), `verifier_url`, and, after P2/P5, `openrouter_inference_base` and `ephemeral_key_source` |

### 5.2 Fields the companion parses (`DeploymentManifest`, `crates/zkapi-companion/src/main.rs:163-215`; `validate_deployment_manifest` `:559-627`)

Same values, plus:

- `protocol_version: 2`
- `proof_backend: "groth16_bn254"`
- `request_charge_cap` (u128)
- `native_asset_wei_per_unit`, `native_price_feed_address`, `native_price_feed_decimals`, `native_price_max_age_seconds`: a Chainlink-style ETH/USD feed. On anvil we must deploy a mock feed *(inferred from `oa_native.rs:384-420` requiring a finalized round)*.
- `unsettled_request_escape_after_seconds` (optional)
- `models` (optional; if empty the default is `openai/gpt-4o-mini`, `:666-668`, which matters only for the local `/v1/models` listing *(inferred)*)

### 5.3 How each binary checks the manifest

**clientd, before starting the companion.** It runs `verifyProofSetup` (`deployments.go:546-579`): SHA-256 of `request.pk`, `request.vk`, `withdrawal.pk` and `withdrawal.vk` in the setup directory must equal the four `*_sha256` pins.

**clientd, before deposits** (`verifyDeploymentCode`, `deployment_checks.go:190-257`), through the pinned RPC and the user's exit RPC:

- the keccak256 of `eth_getCode` for the vault, adapter and Poseidon must equal the `deployment_evidence` pins;
- `proofAdapter()` must equal the adapter;
- the vault getters must equal the manifest: `stateSigningKeyX/Y`, `clearanceSigningKeyX/Y`, `challengePeriod`, `noteTtl`, `maxPauseDuration`, `CONCESSION_ESCAPE_VERSION()==1`, `LEAF_BOUND_EXIT_VERSION()==1`, `minDeposit`;
- on the adapter, `CIRCUIT_ID_HASH() == keccak(circuit_id)`, and `REQUEST_VK_HASH` / `WITHDRAWAL_VK_HASH` equal the vk keccak pins;
- `eth_chainId` must equal `chain_id`.

**clientd, at the companion handshake.** The companion's reported `deployment_id`, contract, asset, unit, circuit and `setup_id` must equal the manifest (`client.go:401-404`).

**companion.**

- It runs `check_setup_directory` (`main.rs:630-658`): `setup_dir/manifest.json` `{circuit_id, setup_id}` must match.
- It runs `check_vault` (`service.rs:824-852`, `chain.rs`): a leaf-bound vault, and `minDeposit` equal to `min_deposit_units`.
- `OA_ZKAPI_CHAIN_ID` must equal `chain_id`.

### 5.4 Notes for our network

- The **proof setup** is circuit-specific, not deployment-specific. We can reuse `protocol/setup/v2-concession-dev` (`setup_id:"dev"`, the pins in `sepolia.json`). **But a "dev" setup's trapdoor is not destroyed** *(inferred from the name and the "development proving setup" comment, `deployments.go:24-27`)*. Whoever holds it could forge proofs against the vault. That is fine for anvil and for Sepolia test money; real value needs an MPC setup (`setup_id:"mpc-1"`, `config.rs:53`).
- On anvil, etch the EntryPoint and SenderCreator only if `gasless` is wanted (`docs/deployment.md:155, 401, 663`). Otherwise set `"gasless": null`.
- Suggested P1 design: `zkapi-clientd init --network custom --deployment-manifest /path/lunarstack.json --verifier-url https://… `. Validate the file with the existing `parseDeploymentIdentity`, and keep the existing byte-pinning per `deployment_id`. Add the id to `deploymentDisplay` (`deployments.go:80-82`) or fall back to `"zkAPI deployment <id>"`.
- serverd needs the matching *trusted* manifest (`--format trusted`) for `zkapi db init` and `zkapi-challenged --deployment` (`crates/zkapi-serverd/src/bin/zkapi-challenged.rs:34`).
- Sepolia password gating in clientd (`internal/zkapi/testnet_password.go:20-55`) calls `{protocol_server_url}/v2/auth` only when a password is configured. Leave it unset.

---

## 6. Open items

- What the org's two usage signatures sign is unknown (closed source). This does not matter for B, and does not matter for A because zkAPI never verifies them.
- No code was built or run; every patch site is from reading the source. The anvil prototype should start with the zero-patch shortcut (replace `sepolia.json` and run anvil with `--chain-id 11155111` behind localhost TLS) to confirm the end-to-end path before writing P1.
