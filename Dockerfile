# Cross-compiles on the build machine's own platform (fast with buildx),
# then copies the static binary into an empty image for the target platform.
FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS build
RUN apk add --no-cache ca-certificates
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH TARGETVARIANT
ARG VERSION=dev
# timetzdata embeds the zone database so TZ works in the empty image.
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GOARM=${TARGETVARIANT#v} \
    go build -trimpath -tags timetzdata -ldflags "-s -w -X main.version=${VERSION}" -o /piholesync .

FROM scratch
LABEL org.opencontainers.image.source="https://github.com/joshuapack/piholesync" \
      org.opencontainers.image.description="Sync secondary Pi-hole v6 servers from a primary"
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /piholesync /piholesync
USER 65532:65532
ENV PIHOLESYNC_CONFIG=/config/config.yaml
ENTRYPOINT ["/piholesync"]
