# Build the inference-router binary
FROM registry.access.redhat.com/ubi10/go-toolset:1.27 AS deps
ENV GOTOOLCHAIN=auto
# distro: UBI go-toolset does not add GOPATH/bin to PATH
ENV PATH="$PATH:/opt/app-root/src/go/bin"
# distro: go-toolset's HOME is /opt/app-root/src, so Go's defaults would miss the cache mounts below.
ENV GOMODCACHE=/go/pkg/mod GOCACHE=/root/.cache/go-build

# Run as root during build (final image uses nonroot)
USER 0

WORKDIR /go/src/github.com/kserve/kserve
COPY --chown=1001:0 go.mod  go.mod
COPY --chown=1001:0 go.sum  go.sum
RUN --mount=type=cache,target=/go/pkg/mod \
    # Retry once: the module proxy resets streams mid-download, and go sets no timeout of its own.
    timeout -v 300 go mod download || timeout -v 300 go mod download

# ---- Build stage (parallel with license on BuildKit) ----
FROM deps AS builder

ARG CMD=router
ARG GOTAGS=""
# go build runs up to GOMAXPROCS compiles at once; lower it on memory-limited builders.
ARG GOMAXPROCS
COPY cmd/${CMD}/ cmd/${CMD}/
COPY pkg/    pkg/
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux GOFLAGS=-mod=readonly go build -tags "${GOTAGS}" -o router ./cmd/${CMD}

# ---- License stage (parallel with build on BuildKit) ----
FROM deps AS license

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go install github.com/google/go-licenses@v1.6.0

ARG CMD=router
COPY cmd/${CMD}/ cmd/${CMD}/
COPY pkg/    pkg/
COPY LICENSE LICENSE
RUN --mount=type=cache,target=/go/pkg/mod \
    go-licenses check ./cmd/${CMD} ./pkg/... --disallowed_types="forbidden,unknown" && \
    go-licenses save --save_path third_party/library ./cmd/${CMD}

# Copy the inference-router into a thin image
FROM registry.access.redhat.com/ubi10/ubi-minimal:latest
RUN microdnf install -y --disablerepo=* --enablerepo=ubi-10-baseos-rpms shadow-utils && \
    microdnf clean all && \
    useradd kserve -m -u 1000
RUN microdnf remove -y shadow-utils

COPY --from=license /go/src/github.com/kserve/kserve/third_party /third_party

WORKDIR /ko-app

COPY --from=builder /go/src/github.com/kserve/kserve/router /ko-app/
USER 1000:1000

ENTRYPOINT ["/ko-app/router"]
