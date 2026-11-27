# syntax=docker/dockerfile:1

# The build stage runs on the host architecture and cross-compiles for the target one:
# no QEMU emulation when building linux/amd64 on an arm64 Mac.
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
# The SQLite driver is pure Go, so CGO is not needed and the binary is static.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/financer . \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
COPY --from=build /out/financer /app/financer
# The data directory is owned by the nonroot user (65532); otherwise the volume would not be writable.
COPY --from=build --chown=65532:65532 /out/data /data
ENV DATA_FILE=/data/financer.db
VOLUME ["/data"]
USER nonroot:nonroot
ENTRYPOINT ["/app/financer"]
