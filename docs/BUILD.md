# Build the local gateway

## Box toolchain

Use Linux and run the commands from the gateway checkout. The operator scripts
use Bash, `/proc` and user-owned processes. The model server runs separately.

| Tool | What to install |
|---|---|
| Go | 1.25 or newer, with a C compiler for race tests |
| Rust | rustup and Cargo. The [fork](../third_party/zkapi) pins its toolchain |
| Node.js | 24 or newer with npm, for deployment and the challenge signer |
| Foundry | `forge`, `anvil` and `cast` from v1.5.1 |
| Host tools | Git, Bash, curl, jq, Python 3, OpenSSL with development headers, pkg-config, GNU coreutils, `ss`, `setsid` and `flock` |
| Onion service | Tor on PATH or at `/usr/sbin/tor` |

Use `foundryup --install v1.5.1` if you manage Foundry with foundryup. This
matches the fork's acceptance suite. Anvil 1.10.1 changed the default gas
schedule and the vault deployment failed its gas check.

## Build from the pinned source

```sh
git submodule update --init third_party/zkapi
bash scripts/build-zkapi.sh
cat run/bin/VERSIONS.txt
```

The gateway pins a fork commit through its Git submodule. The build uses the
checked-out files and leaves Git history alone. The version report lists the
fork HEAD, a `-dirty` suffix for local changes, and each binary's SHA-256.
The binaries use the development proving setup. **Test money only.**

[Starting the gateway](OPERATING.md#start) runs the build automatically.
The stack builds its Go services, installs the signer under `run/signer` and
enables the local Anvil chain ID there. The fork's signer source stays intact.

## Check changes

```sh
bash scripts/check.sh
bash tests/local-ops.sh
```

For fork changes, run the relevant tests inside the submodule. The last command
runs the fork's full acceptance suite on its own chain and can take tens of
minutes. Results go under `third_party/zkapi/.zkapi/acceptance/`.

```sh
(cd third_party/zkapi/zkapi-clientd && go vet ./... && go test ./...)
(cd third_party/zkapi && cargo test --locked -p zkapi-cli -p zkapi-serverd -p zkapi-companion)
(cd third_party/zkapi && npm run test:e2e:v2)
```

The [gateway integration tests](OPERATING.md#tests) use the operator's chain.
The loopback suite resets it and deletes all balances.
