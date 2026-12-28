# Rehearsal-only backend with `libraries` keyed per library (option B of
# docs/HOTPATH-PAXOS-CHARACTERIZATION.md). The Go code is the same as in BASE_IMAGE; only the
# embedded 001 changes, and a SAI index on org_id keeps the whole-organization reads working.
# It exists to measure the key, not to propose this schema. Never deploy it.
ARG BASE_IMAGE
FROM golang:1.26.12-trixie AS builder
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN f=internal/db/migrations/001_initial_schema.cql \
 && sed -i '/^CREATE TABLE IF NOT EXISTS libraries (/,/^);/ s/PRIMARY KEY ((org_id), library_id)/PRIMARY KEY ((org_id, library_id))/' "$f" \
 && test "$(sed -n '/^CREATE TABLE IF NOT EXISTS libraries (/,/^);/p' "$f" | grep -c 'PRIMARY KEY ((org_id, library_id))')" = 1 \
 && printf "\nCREATE INDEX IF NOT EXISTS libraries_org_sai ON libraries (org_id) USING 'sai';\n" >> "$f" \
 && CGO_ENABLED=0 go build -ldflags="-w -s" -o sesamefs ./cmd/sesamefs
FROM ${BASE_IMAGE}
COPY --from=builder /build/sesamefs /app/sesamefs
