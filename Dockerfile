# syntax=docker/dockerfile:1
ARG GO_IMAGE=golang:1.27-bookworm
FROM ${GO_IMAGE} AS builder
WORKDIR /project
COPY build/compile.sh build/healthcheck.go build/integrate.sh build/adapt.go build/known-releases.sha256 build/
COPY extensions/ extensions/
COPY LICENSE ATTRIBUTION.txt ./
ARG VM_VERSION=latest
ARG VM_SHA256
RUN --mount=type=cache,target=/root/.cache/go-build \
    sh build/compile.sh /out

COPY config/downsampling.example.yml /project/config/downsampling.example.yml
RUN set -eu; \
    dir=$(mktemp -d); \
    /out/victoria-metrics -httpListenAddr=127.0.0.1:8428 -storageDataPath="$dir" \
      -memory.allowedBytes=128MB -retentionPeriod=5y -local.visibilityInterval=500ms \
      -local.downsamplingConfig=/project/config/downsampling.example.yml & pid=$!; \
    trap 'kill "$pid" 2>/dev/null || true' EXIT; \
    for i in $(seq 1 60); do \
      if /out/vm-healthcheck-r5 2>/dev/null; then break; fi; \
      kill -0 "$pid" || { echo '[ERROR] stage=startup' >&2; exit 1; }; sleep 1; \
    done; \
    /out/vm-healthcheck-r5 || { echo '[ERROR] stage=healthcheck' >&2; exit 1; }; \
    kill -TERM "$pid"; wait "$pid"; trap - EXIT; rm -rf "$dir"; \
    mv /out/vm-healthcheck-r5 /vm-healthcheck-r5 && \
    chown 65532:65532 /out/data && chmod 1777 /out/tmp

FROM scratch
COPY --from=builder /out/ /
COPY --from=builder --chmod=0755 /vm-healthcheck-r5 /vm-healthcheck-r5
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
USER 65532:65532
RUN ["/vm-healthcheck-r5", "--version"]
EXPOSE 8428
ENTRYPOINT ["/victoria-metrics","-storageDataPath=/data"]
