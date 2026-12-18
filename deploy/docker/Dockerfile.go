# syntax=docker/dockerfile:1
# Dockerfile.go: keyd, attest and edge, one target each, as static binaries on
# a small non-root image. The build context is the repository root:
#   docker buildx build --platform linux/amd64 --target keyd \
#     -f deploy/docker/Dockerfile.go -t lunar-keyd .
# No secret, key, manifest or config is baked in; deploy/phala/compose.yml
# supplies them at run time. Base images are pinned by digest.

FROM --platform=$BUILDPLATFORM golang:1.26-bookworm@sha256:3b99e9aac875be108f84977411858dff8155b1ee26f154a4c025139f7b3353ff AS build
ARG TARGETOS=linux
ARG TARGETARCH=amd64
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
# The module has no dependencies (standard library only). -trimpath and an empty
# build ID make the binaries depend on the source and the toolchain only.
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GOFLAGS=-mod=readonly \
    go build -trimpath -buildvcs=false -ldflags='-s -w -buildid=' \
      -o /out/ ./cmd/keyd ./cmd/attest ./cmd/edge

# busybox gives the health checks wget and the attest service a shell.
FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf AS base
# uid 10001 is the same in every lunar image: they share named volumes. /data
# exists with that owner so that a fresh volume mounted there inherits it.
RUN addgroup -g 10001 lunar \
    && adduser -D -H -u 10001 -G lunar lunar \
    && install -d -o 10001 -g 10001 -m 0700 /data
USER 10001:10001

FROM base AS keyd
COPY --from=build /out/keyd /usr/local/bin/keyd
VOLUME ["/data"]
EXPOSE 18722
ENTRYPOINT ["keyd"]

FROM base AS attest
COPY --from=build /out/attest /usr/local/bin/attest
EXPOSE 18723
ENTRYPOINT ["attest"]

FROM base AS edge
COPY --from=build /out/edge /usr/local/bin/edge
# The public half of the proof setup, served under /proofs/. It must come from
# the same checkout as the zkapi image's.
COPY third_party/zkapi/protocol/setup/v2-concession-dev/request.pk \
     third_party/zkapi/protocol/setup/v2-concession-dev/withdrawal.pk \
     third_party/zkapi/protocol/setup/v2-concession-dev/manifest.json \
     /srv/proofs/
EXPOSE 18711 18712 18713 18714 18715
ENTRYPOINT ["edge"]
