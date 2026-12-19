# syntax=docker/dockerfile:1
ARG GO_IMAGE=golang:1.27-bookworm
FROM ${GO_IMAGE}
WORKDIR /project
COPY build/compile.sh build/healthcheck.go build/integrate.sh build/adapt.go build/known-releases.sha256 build/export.sh build/
COPY extensions/ extensions/
COPY LICENSE ATTRIBUTION.txt ./
ENTRYPOINT ["sh", "/project/build/export.sh"]
