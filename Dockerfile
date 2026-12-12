# syntax=docker/dockerfile:1.7
# Build multi-stage: binário estático (CGO desligado) numa imagem distroless sem shell, rodando como não-root.
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/ofci ./cmd/ofci \
    && mkdir -p /out/certs

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/ofci /ofci
# PKI de desenvolvimento gerada na primeira execução. /certs pertence ao nonroot (um volume nomeado herda o dono).
COPY --from=build --chown=nonroot:nonroot /out/certs /certs
ENV PKI_DIR=/certs LOG_FORMAT=json
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/ofci"]
CMD ["serve"]
