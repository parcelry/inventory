# syntax=docker/dockerfile:1

FROM golang:1.23-alpine AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/inventory ./cmd/inventory

FROM gcr.io/distroless/static-debian12:nonroot
LABEL org.opencontainers.image.source=https://github.com/parcelry/inventory
LABEL org.opencontainers.image.title=inventory
LABEL org.opencontainers.image.description="Parcelry inventory service"

COPY --from=build /out/inventory /inventory

# numeric so runAsNonRoot can be verified
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/inventory"]
CMD ["serve"]
