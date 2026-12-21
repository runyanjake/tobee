# The settings web app (tobee-web). Build from the repository root, because
# it shares the user store with the agent:
#   docker build -f web/Dockerfile .
FROM golang:1.25-alpine AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o tobee-web ./web

# --- lint (CI-only): docker build -f web/Dockerfile --target lint . ---
FROM builder AS lint
RUN test -z "$(gofmt -l web internal/store internal/users)" \
 || { echo "gofmt needed:" >&2; gofmt -l web internal/store internal/users >&2; exit 1; }
RUN go vet ./web/... ./internal/store/... ./internal/users/...

# --- test (CI-only): docker build -f web/Dockerfile --target test . ---
FROM builder AS test
RUN go test ./web/... ./internal/store/... ./internal/users/...

# --- runtime image ---
FROM alpine:3.20

# tzdata: the time zone setting is validated against the zone database.
RUN apk add --no-cache ca-certificates tzdata

WORKDIR /app
COPY --from=builder /app/tobee-web .

# data/ is the agent's data directory, bind-mounted: tobee.db holds users and
# settings, and memory/ is where a new user's folder is created.
RUN mkdir -p data/memory

EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s \
  CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1

CMD ["./tobee-web"]
