# Base images pinned by digest (multi-arch index): a rebuild gets the same
# bytes on amd64 and on an arm64 Pi. Bump deliberately.
ARG GO_IMAGE=golang:1.27-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1
ARG RUN_IMAGE=gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

# Build: a static binary, standard library only. Templates and static assets
# are embedded, so even a CSS change needs a rebuild.
FROM ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod ./
COPY cmd/ ./cmd/
COPY internal/ ./internal/
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/storage-monitor ./cmd/storage-monitor

# Run: no shell, no package manager, non-root, nothing to write. The distroless
# base carries time zone data, so TZ works.
FROM ${RUN_IMAGE}
COPY --from=build /out/storage-monitor /storage-monitor
USER 65532:65532
EXPOSE 8080 8081
ENTRYPOINT ["/storage-monitor"]
