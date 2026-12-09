# vault-sync: keeps a Bifrost gateway configured from the ai-proxy vault.
# Build context: this directory (companion/vault-sync).
#
#   docker build -t sctg/ai-frost-vault-sync companion/vault-sync

FROM golang:1.27.4-alpine3.24 AS build
WORKDIR /src
COPY . .
# Static binary: the runtime image needs no libc. TARGETOS/TARGETARCH are set by buildx so
# the same Dockerfile produces the amd64 and the arm64 image.
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
    go build -trimpath -ldflags="-s -w" -o /out/vault-sync ./cmd/vault-sync

FROM alpine:3.23
# ca-certificates: the Worker is reached over HTTPS. A shell is kept (alpine) so that a
# Kubernetes exec probe can test the readiness file.
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 vaultsync
COPY --from=build /out/vault-sync /usr/local/bin/vault-sync
USER 10001
ENTRYPOINT ["/usr/local/bin/vault-sync"]
