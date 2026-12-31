# Build stage
# Pass --build-arg BUILD_TAGS=sealdebug to enable debug mode (sealed sandboxes keep SSH open).
FROM golang:1.25-alpine AS builder
ARG BUILD_TAGS=""
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath ${BUILD_TAGS:+-tags $BUILD_TAGS} -o billing ./cmd/billing/
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -o broker  ./cmd/broker/
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -o acctbroker ./cmd/acctbroker/

# ── sandbox ────────────────────────────────────────────────────────────────────
FROM alpine:3.19 AS sandbox
RUN apk add --no-cache ca-certificates tzdata
WORKDIR /app
COPY --from=builder /app/billing .
ENTRYPOINT ["./billing"]

# ── broker ─────────────────────────────────────────────────────────────────────
FROM alpine:3.19 AS broker
RUN apk add --no-cache ca-certificates tzdata
WORKDIR /app
COPY --from=builder /app/broker .
ENTRYPOINT ["./broker"]

# ── acctbroker ─────────────────────────────────────────────────────────────────
FROM alpine:3.19 AS acctbroker
RUN apk add --no-cache ca-certificates tzdata
RUN mkdir -p /data && chown -R nobody:nogroup /data
ENV DB_PATH=/data/acctbroker.db
WORKDIR /app
COPY --from=builder /app/acctbroker .
USER nobody
ENTRYPOINT ["./acctbroker"]
