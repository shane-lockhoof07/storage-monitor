# Base images pinned by digest (multi-arch index): a rebuild gets the same
# bytes on amd64 and on an arm64 Pi. Bump deliberately.
ARG GO_IMAGE=golang:1.27-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280
ARG RUN_IMAGE=gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

# Build: a static binary, standard library only. Templates and static assets
# are embedded, so even a CSS change needs a rebuild.
FROM ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod ./
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/storage-monitor ./cmd/storage-monitor

# Run: no shell, no package manager, non-root, nothing to write. The distroless
# base carries time zone data, so TZ works.
FROM ${RUN_IMAGE}
COPY --from=build /out/storage-monitor /storage-monitor
USER 65532:65532
EXPOSE 8080 8081
ENTRYPOINT ["/storage-monitor"]
