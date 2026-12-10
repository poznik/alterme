# syntax=docker/dockerfile:1

# Build stages run on the build machine and cross-compile for the target.
FROM --platform=$BUILDPLATFORM node:24-alpine AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS core
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod ./
COPY cmd/ cmd/
COPY internal/ internal/
COPY --from=web /src/web/dist/ internal/webui/dist/
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" \
    -o /out/alterme-core ./cmd/alterme-core

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=core /out/alterme-core /alterme-core
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/alterme-core"]
