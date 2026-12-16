# Public demo image (ADR-0003): one container, five services in one binary.
# Built by Render from the repository root:
#   Dockerfile Path: deploy/demo/Dockerfile
#   Docker Context:  .
#   Health Check Path: /healthz

FROM golang:1.27-alpine AS build

ARG VERSION=dev
ARG COMMIT=unknown

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" \
      -o /out/orbit-demo ./cmd/orbit-demo

# Distroless: no shell, no package manager, runs as nonroot (uid 65532).
# The static image already carries CA certificates for TLS to Aiven.
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build /out/orbit-demo /usr/local/bin/orbit-demo

ENV PORT=10000
EXPOSE 10000

USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/orbit-demo"]
