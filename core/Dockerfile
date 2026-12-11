# syntax=docker/dockerfile:1

# Build stages run on the build machine and cross-compile for the target.
FROM --platform=$BUILDPLATFORM node:24-alpine AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS core
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY internal/ internal/
COPY --from=web /src/web/dist/ internal/webui/dist/
COPY --from=web /src/web/dist-gate/ internal/gateui/dist/
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" \
    -o /out/alterme-core ./cmd/alterme-core
# distroless has no shell: create the directories here and copy them over.
# /run/alterme/* are mount points of volumes shared with the proxy and the
# system components.
RUN mkdir -p /out/data /out/backups /out/run/alterme/proxy /out/run/alterme/nats /out/run/alterme/postgres /out/run/alterme/instances

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=core /out/alterme-core /alterme-core
# A fresh named volume mounted at /data takes this owner.
COPY --from=core --chown=65532:65532 /out/data /data
COPY --from=core --chown=65532:65532 /out/backups /backups
COPY --from=core --chown=65532:65532 /out/run/alterme /run/alterme
USER nonroot:nonroot
EXPOSE 8443
ENTRYPOINT ["/alterme-core"]
