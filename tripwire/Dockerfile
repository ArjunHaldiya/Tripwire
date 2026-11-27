# Build context is ./tripwire. Static binary, runs on arm64 and amd64.
FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/tripwire ./cmd/tripwire

FROM alpine:3.20
RUN apk add --no-cache ca-certificates
COPY --from=build /out/tripwire /app/tripwire
# tripwire.yaml is mounted at /app/tripwire.yaml by docker-compose
ENTRYPOINT ["/app/tripwire"]
CMD ["-config", "/app/tripwire.yaml"]
