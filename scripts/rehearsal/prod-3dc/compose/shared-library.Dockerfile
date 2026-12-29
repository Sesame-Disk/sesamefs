# Rehearsal-only backend with shared-library.patch: candidate fixes for several people writing to
# one library, each off until SESAMEFS_REHEARSAL_PROTO names it. Never deploy it. See
# docs/PAXOS-GRANULARITY-CHARACTERIZATION.md.
ARG BASE_IMAGE
FROM golang:1.26.12-trixie AS builder
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN sed -i 's/\r$//' internal/api/seafhttp.go internal/api/v2/fs_helpers.go internal/api/v2/files.go internal/db/identity_authority.go scripts/rehearsal/prod-3dc/compose/shared-library.patch \
 && git apply --verbose scripts/rehearsal/prod-3dc/compose/shared-library.patch \
 && CGO_ENABLED=0 go build -ldflags="-w -s" -o sesamefs ./cmd/sesamefs
FROM ${BASE_IMAGE}
COPY --from=builder /build/sesamefs /app/sesamefs
