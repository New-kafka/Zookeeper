# Build stage: static binary, no cgo. No vendor/ directory is used; modules are downloaded.
FROM golang:1.22-alpine AS build
WORKDIR /src

ENV CGO_ENABLED=0 \
    GOFLAGS=-mod=mod

# Dependencies first for layer caching.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/zookeeper ./cmd/main.go

# Runtime stage.
FROM alpine:3.20

RUN apk add --no-cache curl ca-certificates tzdata \
    && addgroup -S app \
    && adduser -S -G app app

WORKDIR /app
COPY --from=build /out/zookeeper /app/zookeeper
# Default config; deployments mount the real config over /app/config.
COPY config/sample-config.yml /app/config/config.yml

USER app
EXPOSE 8000

ENTRYPOINT ["/app/zookeeper"]
