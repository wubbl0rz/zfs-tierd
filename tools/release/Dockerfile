# syntax=docker/dockerfile:1.29.0@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
#
# Everything a zfs-tierd release builds, in one multi-stage build.
# tools/release.sh runs it with the release's commit as the context
# (git archive), never the working tree:
#
#   git archive HEAD | docker buildx build -f tools/release/Dockerfile \
#     --build-arg VERSION=1.2.0 --build-arg SOURCE_DATE_EPOCH=<commit time> \
#     --target out --output type=local,dest=dist/v1.2.0 -
#
# Network: only the steps that download (ADD, apt-get, go mod download)
# have it; every other RUN is --network=none. Every download is checked:
# ADD --checksum, Debian's signed apt, go.sum.
#
# Images by digest (a tag can move); Go and nfpm by sha256. A newer
# version only when it is at least 7 days old.
ARG DEBIAN=debian:trixie-20261123-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0

# Go of go.mod (its toolchain line, else its go line; release.sh's
# preflight compares), the official tarball; its sha256 from
# https://go.dev/dl/?mode=json&include=all (2026-12-16).
ARG GO_VERSION=1.27.4
ARG GO_SHA256=7226736c2339719cda28fbf3a54d71aa63bcefe376e98cef00034268dab24840
# nfpm (https://nfpm.goreleaser.com) makes the .debs. 2.49.0
# (2026-11-12): the sha256 of its checksums.txt (2026-12-16).
ARG NFPM_VERSION=2.49.0
ARG NFPM_SHA256=2afaa5ffb5e3493402e31e7c67a5a1fb42133e3f66fc315ca0051934125561c7

ARG VERSION=0.0.0-dev
ARG SOURCE_DATE_EPOCH=0

# ---------------------------------------------------------------------
# Go and the source.

FROM ${DEBIAN} AS go
# go mod download needs the CA certificates (Debian's signed apt).
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*
ARG GO_VERSION
ARG GO_SHA256
ADD --checksum=sha256:${GO_SHA256} https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz /tmp/go.tar.gz
RUN --network=none tar -C /usr/local -xzf /tmp/go.tar.gz && rm /tmp/go.tar.gz
ENV PATH=/usr/local/go/bin:$PATH GOTOOLCHAIN=local CGO_ENABLED=0 GOFLAGS=-buildvcs=false
WORKDIR /src
# Only go.mod and go.sum: this layer stays cached until they change.
COPY go.mod go.sum ./
RUN go mod download && go mod verify

FROM go AS src
COPY . .
# From here on no network: GOPROXY=off makes a missing module an error.
ENV GOPROXY=off GOFLAGS="-buildvcs=false -mod=readonly"

# release.sh's preflight, at the commit to release.
FROM src AS check
RUN --network=none set -e; \
    bad=$(gofmt -l .); [ -z "$bad" ] || { echo "gofmt -l: $bad" >&2; exit 1; }; \
    go vet ./...

# ---------------------------------------------------------------------
# The .debs (tools/nfpm.yaml) and the standalone tarballs
# (tools/release/package.sh, which also checks the .debs).

FROM ${DEBIAN} AS nfpm
ARG NFPM_VERSION
ARG NFPM_SHA256
ADD --checksum=sha256:${NFPM_SHA256} https://github.com/goreleaser/nfpm/releases/download/v${NFPM_VERSION}/nfpm_${NFPM_VERSION}_Linux_x86_64.tar.gz /tmp/nfpm.tar.gz
RUN --network=none tar -xzf /tmp/nfpm.tar.gz -C /usr/local/bin nfpm && rm /tmp/nfpm.tar.gz

FROM src AS packages
COPY --from=nfpm /usr/local/bin/nfpm /usr/local/bin/nfpm
ARG VERSION
ARG SOURCE_DATE_EPOCH
RUN --network=none tools/release/package.sh "${VERSION}" /out

# lintian on the .debs; it decides nothing about their bytes.
FROM ${DEBIAN} AS lint
RUN apt-get update && apt-get install -y --no-install-recommends lintian && rm -rf /var/lib/apt/lists/*
COPY --from=packages /out/ /debs/
RUN --network=none lintian --fail-on error,warning /debs/*.deb && touch /lint-ok

# ---------------------------------------------------------------------
# SHA256SUMS of the release files (signed afterwards, on the
# maintainer's machine).

FROM ${DEBIAN} AS sums
WORKDIR /r
COPY --from=packages /out/ ./
# Only so that lint runs: out takes /r alone.
COPY --from=lint /lint-ok /tmp/
RUN --network=none sha256sum *.deb *.tar.gz >SHA256SUMS

# What release.sh gets in OUT/vX/.
FROM scratch AS out
COPY --from=sums /r/ /

# ---------------------------------------------------------------------
# The image of the repository container (tools/repo.sh; release.sh runs
# it with --network none): builds the apt repository, checks every
# signature with the public key alone. No secret key ever comes into it.

FROM ${DEBIAN} AS repotools
RUN apt-get update && apt-get install -y --no-install-recommends gpg gpgv gpgconf dpkg-dev && \
    rm -rf /var/lib/apt/lists/*
WORKDIR /src
COPY tools/repo.sh tools/repo-site.sh tools/pages-check.sh tools/nfpm.yaml tools/
COPY deploy/apt/zfs-tierd.asc deploy/apt/
COPY guide/install.md guide/

# release.sh --test: the release tools' tests (tools/), in the release's
# own tools, without network.
FROM repotools AS test
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates gpg-agent && \
    rm -rf /var/lib/apt/lists/*
COPY --from=go /usr/local/go /usr/local/go
COPY --from=go /root/go/pkg/mod /gomod
ENV PATH=/usr/local/go/bin:$PATH GOTOOLCHAIN=local CGO_ENABLED=0 GOPROXY=off GOFLAGS="-buildvcs=false -mod=readonly" \
    GOMODCACHE=/gomod HOME=/tmp GOCACHE=/tmp/gocache TMPDIR=/tmp
COPY . .
USER nobody
RUN --network=none go test -count=1 ./tools/
