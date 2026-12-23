FROM golang:1.25-alpine AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o tobee-web ./web/cmd/tobee-web

FROM builder AS lint
RUN test -z "$(gofmt -l web internal)" \
 || { echo "gofmt needed:" >&2; gofmt -l web internal >&2; exit 1; }
RUN go vet ./web/... ./internal/...

FROM builder AS test
RUN go test ./web/... ./internal/...

FROM alpine:3.20

RUN apk add --no-cache ca-certificates tzdata

WORKDIR /app
COPY --from=builder /app/tobee-web .

RUN mkdir -p data/memory

EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s \
  CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1

CMD ["./tobee-web"]
