# Build the inference-router binary
FROM registry.access.redhat.com/ubi9/go-toolset:1.26 AS deps
ENV GOTOOLCHAIN=auto
# distro: UBI go-toolset does not add GOPATH/bin to PATH
ENV PATH="$PATH:/opt/app-root/src/go/bin"

# Run as root during build (final image uses nonroot)
USER 0

WORKDIR /go/src/github.com/kserve/kserve
COPY --chown=1001:0 go.mod  go.mod
COPY --chown=1001:0 go.sum  go.sum
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

# ---- Build stage (parallel with license on BuildKit) ----
FROM deps AS builder

ARG CMD=router
ARG GOTAGS=""
COPY cmd/${CMD}/ cmd/${CMD}/
COPY pkg/    pkg/
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    cg=/sys/fs/cgroup; echo "gomaxprocs-trial: start nproc=$(nproc) cap=16 limit=$(cat $cg/memory.max $cg/memory/memory.limit_in_bytes 2>/dev/null | tr '\n' ' ')"; \
    GOMAXPROCS=16 CGO_ENABLED=0 GOOS=linux GOFLAGS=-mod=readonly go build -tags "${GOTAGS}" -o router ./cmd/${CMD}; rc=$?; \
    echo "gomaxprocs-trial: end rc=$rc peak=$(cat $cg/memory.peak $cg/memory/memory.max_usage_in_bytes 2>/dev/null | tr '\n' ' ') events=$(cat $cg/memory.events $cg/memory/memory.oom_control 2>/dev/null | tr '\n' ' ')"; \
    exit $rc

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
FROM registry.access.redhat.com/ubi9/ubi-minimal:latest
RUN microdnf install -y --disablerepo=* --enablerepo=ubi-9-baseos-rpms shadow-utils && \
    microdnf clean all && \
    useradd kserve -m -u 1000
RUN microdnf remove -y shadow-utils

COPY --from=license /go/src/github.com/kserve/kserve/third_party /third_party

WORKDIR /ko-app

COPY --from=builder /go/src/github.com/kserve/kserve/router /ko-app/
USER 1000:1000

ENTRYPOINT ["/ko-app/router"]
