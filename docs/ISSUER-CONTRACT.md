# The issuer contract

zkAPI's server (`zkapi-serverd`, "serverd" below) does not serve the model. For
each paid session it asks a separate key system, the issuer, for a short-lived
API key with a spending limit, and later asks how much that key spent. It uses
five HTTP calls in the shape of OpenRouter's key-management API. `keyd` in this
repository is one issuer. A provider's own key system can be another if it
answers the same calls. This page says what the issuer must do and who loses
money when it does not.

**What this page describes.** The zkAPI fork
[dmarzzz/zkapi](https://github.com/dmarzzz/zkapi) at commit
[`ed14d8a`](https://github.com/dmarzzz/zkapi/commit/ed14d8a454655bc8fabc1651a5aff72d3eb5bc8d),
pinned here as `third_party/zkapi`. The source of truth is
`crates/zkapi-serverd/src/openrouter.rs` in that tree, with the lease path in
`processor_v2.rs`. Upstream may change them in any release, and then the code is
right and this page is wrong. `openrouter.rs` at this commit is identical to
upstream `ethereum/zkapi` at `cb8c379` (compared with `git diff`). Paths that
start with `S/` are under `third_party/zkapi/crates/zkapi-serverd/src/` at that
commit. Other paths are in this repository.

**What has been tested.** Only `keyd` has been run against the check at the end
of this page. The equivalents in other key systems (LiteLLM virtual keys,
Bifrost, OpenRouter's own API, any other) have not been tested against this
contract by this project.

## The five calls

Every call goes to `{base}`, the value of serverd's `--openrouter-api-base`
(`S/openrouter.rs:75,83-89`), carries `Authorization: Bearer <management key>`
(`:109`), and times out after 30 seconds (`:66-68`).

| Call | serverd sends | serverd requires in the answer |
|---|---|---|
| `POST {base}/v1/keys` | `{"name": "zkapi-<client_request_id>", "limit": <USD>, "expires_at": "YYYY-MM-DDTHH:MM:SSZ", "include_byok_in_limit": true}` (`S/openrouter.rs:98-105`, name at `S/processor_v2.rs:1274`) | A 2xx status and `{"key": "<plaintext key>", "data": {...}}`. `key` and `data.hash` are not empty (`:129-133`). `data.limit` equals the request within `max(2.2e-16, limit × 1e-9)` (`:134-137`). `data.expires_at` is the same string, or the same with `.000Z` in place of `Z` (`:138-142`, `:387-394`). `data.include_byok_in_limit` is true (`:143`). On a wrong echo serverd deletes the key and issues no lease (`:143-149`). |
| `GET {base}/v1/keys/{hash}` | nothing | A 2xx status and `{"data": {"usage", "byok_usage", "disabled"}}`. `usage` and `byok_usage` are USD numbers, both present and not negative. The key's spend is their sum (`:179-196`). |
| `PATCH {base}/v1/keys/{hash}` | `{"disabled": true}` | A 2xx status and `data.disabled` true (`:221-234`). Only in the background cleanup of a finished lease does a 404 count as done (`:283-306`). |
| `DELETE {base}/v1/keys/{hash}` | nothing | A 404, or a 204, or another 2xx whose body has `"deleted": true` (`:249-266`). |
| `GET {base}/v1/keys?offset=N` | nothing | A 2xx status and `{"data": [{"hash", "name", ...}]}`. serverd starts at offset 0, adds the length of each page, stops at an empty page, and gives up once the offset passes 10,000 (`:317-362`). It keeps the keys whose `name` matches exactly. |

`limit` is a whole number of micro-dollars divided by one million
(`S/processor_v2.rs:1228-1229,1278`). `{hash}` is whatever the issuer returned
as `data.hash` (`S/openrouter.rs:87-89`). `include_byok_in_limit` and
`byok_usage` belong to an OpenRouter feature: an issuer without it echoes `true`
and reports 0, as keyd does (`internal/keyd/server.go:174,242`). Because a 404
on DELETE counts as deleted, the issuer must not answer 404 for a key that can
still be spent. The list call serves to delete by name whatever a failed earlier
attempt at the same lease may have created (`S/processor_v2.rs:1363-1379`) and
to clean up a finished lease with no recorded hash (`:3481-3485`).

## Routes the user's client fetches

serverd calls none of these. The user's `zkapi-clientd` fetches them without a
key. All three exist in keyd. Client paths are under
`third_party/zkapi/zkapi-clientd/internal/zkapi/`.

| Route | Fetched from | Required shape | keyd |
|---|---|---|---|
| `GET /chat/model-tickets` (model tiers) | the manifest's `privacy_mode.issuer_url` (`model_budget.go:45-50`) | `{"<model id>": <tier>}`, not empty. Tiers 1 and 2 give a $1 lease budget, 3 and 8 give $2, 5 gives $3, 25 gives $4.50, 100 gives $6. Any other tier above 0 blocks that model. A tier of 0 or above 9,007,199,254,740,991, or a model id that is empty or has white space at either end, makes the client refuse the whole list (`model_policy_unavailable`), so no model gets a budget (`model_budget.go:16-31,102-118,155-158`). | `internal/keyd/policy.go:77-80` |
| `GET /chat/pinned-models` (disabled models) | the same origin | `{"disabled_models": [...]}`. The array must be present and not null (`model_budget.go:119-136`). | `policy.go:82-88` |
| `GET /models` (model list) | the inference base, which ends in `/v1` | The OpenAI list shape, `{"data": [{"id": ...}]}`, not empty (`model_budget.go:215-254`). | `policy.go:62-75`. Needs no key unless `models_public` is false. |

The paid route is `POST {inference base}/chat/completions` with the lease key as
bearer (`client.go:553-559`). The lease names the inference base:
`--openrouter-inference-base` if set (the fork's addition), otherwise
`{base}/v1` (`S/processor_v2.rs:1432-1435`, `S/openrouter.rs:79-81`). The
wallet refuses a lease whose inference base is not the one in its manifest
(`third_party/zkapi/crates/zkapi-companion/src/service.rs:2895-2901`).

## Timing

| Rule | What it means for the issuer | Code |
|---|---|---|
| Each call has 30 seconds. | A slower answer is an error to serverd, even if the issuer finishes the work. | `S/openrouter.rs:66-68` |
| Key creation runs while serverd holds its issuance lock, one mutex for the whole server. A lease request takes it before it reserves the payment and holds it until it returns. Under it serverd checks the price quote and the proof, makes several chain RPC reads (the price feed for a new request, and the vault's used-nullifier flag before and after the create), on a retry lists and deletes keys by name, makes the create call, and writes the lease to its database. | Lease requests are served one at a time. A create that takes one second delays every lease request waiting behind it by one second. A create that hangs holds all of them for up to 30 seconds. Disable, usage read and delete do not take this lock, only a lock for the one lease. | `S/processor_v2.rs:482`, `:1230`, `:1266-1298`, `:1360-1371`, `:1425-1427`, `:1509-1564`; chain reads `S/native_billing.rs:865-878`, `:922-942`; per-lease lock `S/processor_v2.rs:2276`, `:2485-2488` |
| The usage read comes at least one grace period after the disable. serverd sends the PATCH, waits `--openrouter-settlement-grace-seconds`, sends the GET, requires `disabled` true, stores the usage, then sends the DELETE. The grace is 5 seconds by default and in both shipped configurations. | The number read at that one GET is what the user is charged. Everything the key will ever cost has to be in `usage` by then. The same steps run when the user's client retires a lease early. | `S/processor_v2.rs:3357-3401`, `:3273`, `:2445-2503`; `deploy/local/stack.env:22`, `deploy/phala/compose.yml:44` |
| serverd does not disable a key at its expiry. `expires_at` is the time of the create plus 300 seconds (default and shipped). Settlement of a lease that ran to its end starts one grace period after that. | The issuer enforces `expires_at` itself. | `S/processor_v2.rs:1417`, `:1501`, `S/nullifier_store.rs:2110-2121`; `deploy/local/stack.env:21`, `deploy/phala/compose.yml:43` |
| A lease has a settlement deadline: the time its lease row was written, plus the lease lifetime, the grace and `--openrouter-settlement-deadline-seconds`. The row is written when the request is accepted, and written again with a new time when the request is retried after an attempt that ended without a key. In both shipped configurations that is 300 + 5 + 14,400 = 14,705 seconds (4 hours 5 minutes 5 seconds). The flag's default is 21,600. | Until then serverd retries failed calls. After it, serverd charges without asking for a usage number again (next table). | `S/processor_v2.rs:1054-1059`, `:1974-1978`; retry `:1329-1334`, `:1371-1379`, `:1936-1953`; `S/config.rs:7`; `deploy/local/stack.env:21-23`, `deploy/phala/compose.yml:43-45` |

## Who loses what

"Budget" is the lease's limit. "Deadline" is the settlement deadline above.

| What happens | Who loses | Code |
|---|---|---|
| The issuer lets a key spend more than its limit, for example by recording spend only after each response while requests run in parallel. | The operator. serverd charges the user the budget at most and marks the lease `usage_clamped`. The spend above the budget is not paid by anyone. | `S/processor_v2.rs:3276-3285,3316-3329`, `S/native_billing.rs:266-288` |
| The issuer reports less than it served, for example because the cost of a request that was still running at the disable arrives after the usage read. | The operator, by the difference. serverd charges what the one read says. | `S/processor_v2.rs:3264,3278` |
| The issuer reports more than it served. | The user, up to the budget. serverd has no second source for the number. | the same lines |
| The issuer is unreachable, answers with errors, keeps reporting the key as enabled, or no longer knows the key, and this lasts until the settlement deadline. | The user. Every lease whose key may have been handed out is charged its full budget at the deadline, whatever was used, and is marked `deadline_worst_case`. The operator is paid for work that was not done. | `S/processor_v2.rs:2164-2173` (sweep), `:3053-3075` (charge) |
| The usage was read but the DELETE keeps failing until the deadline. | Nobody extra. The lease is charged the usage that was read. serverd retries the delete in the background, at most one hour apart. | `S/processor_v2.rs:3009-3052`, `:3460-3511`, `:87` |
| The create call fails, times out, or echoes wrong values. | The user gets no key for that request. The lease was never delivered and settles at zero. | `S/processor_v2.rs:1439-1448`, `:2148-2154` |
| Reported usage is not a whole number of micro-dollars, or its price in ETH is not a whole number of gwei. | The user, twice per lease. serverd rounds the usage up to whole micro-dollars (less than $0.000001), then rounds the charge up to whole gwei (less than 1 gwei), never above the solvency bound of the request. | `S/pricing.rs:9-14`, `S/native_billing.rs:278-279,319-339` |
| keyd only: a request is still running when its key is disabled or expires. | The user. keyd cuts the request off and charges its reserved worst case, unless the model server had already reported the token count. | `internal/keyd/meter.go:94-105,182-202`, `internal/keyd/proxy.go:412-417` |
| keyd only: keyd stops while requests are running. | The operator. Their reservations are not kept across a restart, so they are not charged. | `internal/keyd/store.go:59-60,92` |

## What the issuer learns, and what it must do

**What it learns.** For every lease the issuer sees the key name, the budget,
the expiry, and the times of the create, disable, usage and delete calls. The
name is `zkapi-<client_request_id>`, and serverd stores the lease, its proof
and its charge under the same `client_request_id`
(`S/processor_v2.rs:1244-1246,1274`). The name is therefore a join key: whoever
holds both the issuer's records and serverd's can match a key's traffic to its
payment record. Whoever checks the lease key on the inference route also reads
every request made with it: keyd parses each body to cap and meter it
(`internal/keyd/proxy.go:88-147`). Who can look inside keyd, and what the
payment record gives away, is in [TRUST.md](TRUST.md).

| The issuer must | Why | How keyd does it |
|---|---|---|
| Guard the management key. | Its holder can create keys with any limit and expiry, which is inference no deposit pays for, can list every key with its name, and can disable or delete any key. Deleting keys before they are settled makes their users pay the full budget at the deadline. | Takes the key from the environment or a file, never the command line, and compares SHA-256 digests in constant time (`internal/keyd/config.go:25-27,108-114`, `internal/keyd/server.go:127-140`). Both shipped configurations keep the management URL on loopback or a private Docker network (`scripts/stack-up.sh:309,322`, `deploy/docker/zkapi-run.sh:112,125`). |
| Return the plaintext key once. | serverd takes it from the create answer and never asks again (`S/openrouter.rs:150-153,270-273`). | Stores only the key's SHA-256 hash (`internal/keyd/keys.go:16-30`, `internal/keyd/store.go:24-40`). |
| Enforce the limit before forwarding a request, also when requests run in parallel. | serverd clamps the charge to the budget, so overspend is the operator's loss. | Reserves each request's worst-case cost under one lock and answers 402 when the remaining limit does not cover it (`internal/keyd/meter.go:107-136`, `internal/keyd/proxy.go:201-218`). |
| Enforce `expires_at`. | serverd does not. | Refuses an expired key and stops requests that are running when it expires (`internal/keyd/keys.go:58-61`, `internal/keyd/meter.go:134,182-186`). |
| Make `usage` final when a key is disabled. | serverd reads it once, one grace period later. | Settles every running request of the key and stops it before the PATCH is answered (`internal/keyd/store.go:195-215`, `internal/keyd/meter.go:188-202`). |
| Keep each key and its usage until the DELETE. | A key the issuer no longer knows is charged at its full budget at the deadline. | Writes its state file with an fsync on every create, disable, delete and charge above zero, and does not answer 404 before a deletion is on disk (`internal/keyd/store.go:105-156,217-240`, `internal/keyd/meter.go:151-162`). |

**What keyd writes down.** One log line per request that got a reservation:
the time, the route, the first 8 hex digits of the key's hash, the model, the
status, the request and response sizes, the cost in nano-dollars and an outcome
word (`internal/keyd/logging.go:27-39`, `internal/keyd/proxy.go:224`). A
request refused before that (bad key, bad body, limit reached, body too large)
gets a `rejected` line instead: the route, the hash prefix (empty when the key
check failed), the status and a reason (`logging.go:41-49`,
`internal/keyd/server.go:122-125`). One line per management call: the
operation, the hash prefix and the status (`logging.go:51-54`). keyd also logs
a failed write of its state file with the filesystem error, at startup its
listen address, state directory, upstream URL and the counts of models and
keys, and a line at shutdown (`logging.go:56-74`). No log call passes a body or
a key: the request and management lines take only the fields above, and every
refusal reason is one of a fixed set of strings (call sites
`proxy.go:183-216`, `server.go:147`; parse errors `proxy.go:97-143`). The state
file holds, for each key until it is deleted, the hash, name, limit, expiry,
usage, disabled flag and creation time (`internal/keyd/store.go:27-45`). These records show which
requests shared a key and, through the name, which lease paid for them.

## The check

`cmd/issuer-check` tests an issuer from the outside. The management key comes
from `ISSUER_MANAGEMENT_KEY`.

```
go run ./cmd/issuer-check --base http://127.0.0.1:18722
go run ./cmd/issuer-check --base http://127.0.0.1:18722 \
  --inference-base https://issuer.example/v1 --model MODEL \
  --input-usd-per-mtok 0.05 --output-usd-per-mtok 0.1
```

Level one makes the five calls and applies serverd's rules to the answers. It
creates two keys and deletes them. Level two runs only if level one passed and
`--inference-base` is given. It creates three more keys and sends about ten
requests to the model that no deposit pays for, so run it only against an
issuer you operate.

| Level | Check | What it shows |
|---|---|---|
| one | `auth` | List and create refuse a missing and a wrong bearer. serverd does not test this. |
| one | `create` | The echoes of `key`, `hash`, `limit`, `expires_at` and `include_byok_in_limit`. |
| one | `get` | `usage` and `byok_usage` are present, and zero on a new key. |
| one | `list` | Paging by offset ends with an empty page and finds the new key by name. |
| one | `disable`, `get-disabled` | The PATCH answer and the next usage read both say `disabled` true. |
| one | `delete`, `delete-again`, `retire-deleted`, `delete-enabled` | The delete confirmation, a repeated delete, the cleanup of a key that is already gone, and the delete of a key that was never disabled. |
| two | `cap-parallel` | Eight requests sent at once against a key whose limit covers two. The tokens served and the usage reported must both stay within the limit, and at least one request must be refused. |
| two | `usage-final-after-disable` | A key is disabled while a stream is running. The usage read one grace period later must not change after the stream is over. |
| two | `disabled-key-refused` | A request with the disabled key is refused. |
| two | `expired-key-refused` | A request one second after `expires_at` is refused. |

keyd passes both levels in `internal/keyd/issuercheck_test.go`. A toy issuer
that records spend only after each response passes level one and fails
`cap-parallel` and `usage-final-after-disable`
(`internal/issuercheck/toy_test.go`). Passing level one alone therefore does not
mean an issuer is safe to settle against.

Passing both levels is necessary, not sufficient. The check does not show that
key state survives a restart, that a delete is durable before it is
acknowledged, that usage is not over-reported, how long a create takes under
load, or that the issuer's clock agrees with serverd's. The check reads JSON
with Go's parser, not serverd's. Like serverd it refuses a null in `hash`,
`name`, `include_byok_in_limit` or `disabled` of a key object, in every entry
of a list page too. Unlike serverd it matches field names without regard to
case and accepts a field that is given twice (`S/openrouter.rs:44-62`).
`cap-parallel` and `usage-final-after-disable` fail as "inconclusive" when the
model writes too little for the limit to be reached or for the stream to be
still running. Raise `--max-tokens` in that case.
