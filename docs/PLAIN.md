# Running the gateway without a confidential VM

**This gateway runs without a confidential VM: the operator can read prompts.
What it hides is which deposit paid.**

**Draft. This mode has not been run on a public chain, and its containers have
never been started.** What was run: the stub tests in `deploy/docker/test.sh`,
the Go tests, and `edge` and `keyd` as local processes against
`check-public.sh`. No release has images with this mode yet (v0.1.0-rc5 does
not), so a new tag has to be built before anyone can start it.

It is the Sepolia deployment of [PHALA.md](PHALA.md) with the parts that need
dstack taken out: the same template, images and scripts, with your own
hostnames, your own certificate and your own model server. **Use test ETH
only.**

## What is and is not protected

[TRUST.md](TRUST.md) has the full tables. For this mode, read its rows for the
operator of the local prototype: you control the machine.

| claim | what still leaks, or who loses |
|---|---|
| The payment proof does not name the deposit, so a request does not say which deposit paid for it. | The amount spent and the timing can still connect them, and so can a small number of users (TRUST.md, "Who sees what"). The client's IP address does, on a direct connection: your `rpc`, `server` and `keyd` names all see it, and the wallet sends its deposit transaction to the manifest's `rpc_url` (`third_party/zkapi/zkapi-clientd/internal/zkapi/address_funding.go`, `broadcastAddress`), which is your `rpc` name (the edge relays `eth_sendRawTransaction`, `cmd/edge/rpc.go`). So you receive both the deposit and the requests from the user's own address, and the claim holds only for a user who also hides that address. Reaching these names through Tor has not been tried. |
| Nothing hides prompts. | You can read every prompt and answer. So can the model server behind `upstream_base`, and so can a proxy of yours that ends TLS in front. |
| There is no attestation. | `/attestation` answers 404 with a fixed text (`cmd/edge/main.go`, `noAttestation`). `lunar-verify` prints `FAIL fetch attestation: HTTP 404` with that text and `RESULT: FAILED`, and exits 1, whatever pins it is given: the fetch fails before a pin is compared (`cmd/lunar-verify/main.go`, `fetchEvidence`). `cmd/lunar-verify/noattest_test.go` holds this for four sets of flags. A user has only your word and your TLS certificate for what runs here. |
| Encrypted chat (`lunar-v1:`) is not offered. | Its key is only worth pinning when a quote binds it, and the edge does not forward `/v1/lunar-key`. |
| Deposits are test money. | The images hold the development proof setup. Whoever kept its secret can forge proofs and withdraw other people's deposits (TRUST.md, "What users trust"). `init` therefore refuses a manifest of any chain but Sepolia (11155111) while `proof_setup.setup_id` is `dev` or absent (`deploy/docker/sidecar.sh`). This stops a mistake, not an operator who edits the script. |
| Users pay in Sepolia ETH. | You pay your model server for every request that keyd forwards, and deposits are open to anyone, so a paid upstream is given away for test money. |

## What you supply

- A Linux host with Docker Compose. For the vault step, what
  [PHALA.md, Prerequisites](PHALA.md#prerequisites) lists without the Phala
  account: the build tools, a Sepolia RPC URL, a funded Sepolia deployer key,
  and an owner and a treasury address.
- Three public names that resolve to the host, for example `rpc.`, `server.`
  and `keyd.` under one domain. Wallets pin the manifest's bytes and the
  manifest holds these names: a changed name means a new manifest, which a
  wallet that pinned the old one refuses, so users have to withdraw first
  ([OPERATING.md, Upgrade](OPERATING.md#upgrade)).
- A certificate of a public CA that names all three (three names or a wildcard)
  with its key. Or a proxy of your own that ends TLS; you then set
  `LUNAR_TLS_IN_FRONT=yes` and tell your users that the proxy can read prompts.
- An OpenAI-compatible model server that the `keyd` container can reach, its
  key if it wants one, and a price for each model.

Each name is served on port 443, and the edge serves each origin on a port of
its own. The wallet process leaves through a bridge that connects to port 443
only (`third_party/zkapi/zkapi-clientd/internal/shadenet/shadenet.go`,
`connectHandler`), so the origins it calls cannot move to another port; which of
the three it calls was not traced, and this mode keeps all of them on 443. So
you need something that sends each name's port 443 to its edge port: three
addresses on the host, a router that passes TLS through by server name, or your
proxy.

| name | edge port | serves |
|---|---|---|
| `LUNAR_HOST_RPC` | 18711 | the chain RPC relay |
| `LUNAR_HOST_SERVER` | 18712 | `/config.json` (the manifest), proof files, the protocol server and the indexer's `/v1/tree/` routes |
| `LUNAR_HOST_KEYD` | 18714 | inference, and the 404 of `/attestation` |

One name for all three by path does not work today. The edge has a fixed
route table for each listener and no path prefixes (`cmd/edge/main.go`,
`newMux`). The clients join their routes onto the manifest's URLs as text, so a
prefix would probably reach the gateway, but nothing there strips it. That
needs new edge code or a proxy that rewrites paths, and neither was tried.

## Steps

None of the `docker compose` commands below was run.

1. Build a release that has this mode and get its `images.env`, as in
   [PHALA.md, Release](PHALA.md#1-release).
2. Create the vault and fund the challenge signer, exactly as in
   [PHALA.md, Vault](PHALA.md#2-vault). This spends Sepolia ETH. Run one
   gateway for each vault at a time.
3. Write the env file. Start from the file that `vault.sh` wrote and add the
   values of [deploy/phala/env.plain.example](../deploy/phala/env.plain.example).

   ```sh
   cp run/phala/secrets/phala.env run/phala/secrets/plain.env
   grep -v '^#' deploy/phala/env.plain.example >> run/phala/secrets/plain.env
   chmod 600 run/phala/secrets/plain.env
   # Edit the added lines: names, certificate or LUNAR_TLS_IN_FRONT, KEYD_CONFIG.
   ```

4. Render and start.

   ```sh
   bash deploy/phala/render.sh --plain run/phala/images.env
   docker compose -f run/phala/compose.plain.yml --env-file run/phala/secrets/plain.env up -d
   docker compose -f run/phala/compose.plain.yml --env-file run/phala/secrets/plain.env logs init
   ```

   `init` stops with one line that says why if a name, the certificate or the
   manifest is wrong. The services and their health checks are those of
   [deploy/phala/compose.yml](../deploy/phala/compose.yml) without `attest`,
   `onion` and `vllm`.
5. Send port 443 of each name to its edge port (the table above). The edge
   speaks TLS only. With `LUNAR_TLS_IN_FRONT=yes` its certificate comes from a
   CA that `init` makes for that one hop, and your proxy must pass streamed
   answers through without buffering them.
6. From another machine, check that the private paths are closed.

   ```sh
   curl -fsS https://server.gateway.example/config.json \
     | jq -r '.rpc_url, .protocol_server_url, .indexer_url, .privacy_mode.issuer_url' \
     | sort -u | xargs bash deploy/phala/check-public.sh
   ```

   It asks every origin for the management API (`/v1/keys`), `/readyz`,
   `/v1/lunar-key`, `/metrics`, `/v1/dashboard/*` and the other backend routes
   that the edge does not forward, and fails unless each answer is 404, or 403
   from your proxy. The edge's own list is the top of `cmd/edge/main.go`. A
   proxy that routes around the edge has to repeat that list, and this check
   tests that for the paths it knows. It cannot tell the edge's 404 from a
   backend that has no such route, or from one that has the route and no such
   record: the indexer itself answers 404 to `/v1/notes/0/deposit` until note 0
   is deposited, so before the first deposit that one request passes against an
   exposed indexer. The `/metrics` and `/v1/escapes/pending` requests do not
   depend on a record. Run it again after every change to the proxy.
7. Give users the URL of `/config.json`, and the chain id and vault address to
   compare with it. The client steps of [USING.md](USING.md) were not tried
   against this mode. What differs by design: there is no private CA to fetch,
   `clientd.sh` (which hides the public CAs) has no use, and `lunar-verify`
   fails.

The edge reads its certificate once, when it starts. After a renewal, put the
new certificate and key into the env file and start `init` and `edge` again.
