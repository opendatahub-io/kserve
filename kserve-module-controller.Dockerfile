# Build the manager binary
FROM registry.access.redhat.com/ubi9/go-toolset:1.25 AS builder
ENV GOTOOLCHAIN=auto
ENV PATH="$PATH:/opt/app-root/src/go/bin"

USER root
WORKDIR /go/src/github.com/opendatahub-io/kserve-module
COPY kserve-module/go.mod  go.mod
COPY kserve-module/go.sum  go.sum
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY kserve-module/cmd/kserve-module/ cmd/kserve-module/
COPY kserve-module/pkg/              pkg/
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    cg=/sys/fs/cgroup; echo "gomaxprocs-trial: start nproc=$(nproc) cap=16 limit=$(cat $cg/memory.max $cg/memory/memory.limit_in_bytes 2>/dev/null | tr '\n' ' ')"; \
    GOMAXPROCS=16 CGO_ENABLED=0 GOOS=linux GOFLAGS=-mod=readonly go build -a -o manager ./cmd/kserve-module; rc=$?; \
    echo "gomaxprocs-trial: end rc=$rc peak=$(cat $cg/memory.peak $cg/memory/memory.max_usage_in_bytes 2>/dev/null | tr '\n' ' ') events=$(cat $cg/memory.events $cg/memory/memory.oom_control 2>/dev/null | tr '\n' ' ')"; \
    exit $rc

# Collect kserve + odh-model-controller manifests
COPY kserve-module/hack/  hack/
COPY config/               ../config/
RUN bash hack/get_kserve_manifests.sh

# Runtime
FROM registry.access.redhat.com/ubi9/ubi-minimal:latest
RUN microdnf install -y --disablerepo=* --enablerepo=ubi-9-baseos-rpms shadow-utils && \
    microdnf clean all && \
    useradd kserve -m -u 1000 && \
    microdnf remove -y shadow-utils
COPY --from=builder /go/src/github.com/opendatahub-io/kserve-module/manager /manager
COPY --from=builder /go/src/github.com/opendatahub-io/kserve-module/opt/manifests/ /opt/manifests-template/
USER 1000:1000
ENTRYPOINT ["/manager"]
