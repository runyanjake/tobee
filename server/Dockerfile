FROM golang:1.25-alpine AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o tobee ./server/cmd/tobee

FROM builder AS lint
RUN test -z "$(gofmt -l .)" || { echo "gofmt needed:" >&2; gofmt -l . >&2; exit 1; }
RUN go vet ./...

# Search shells out to grep, so tests run against the GNU grep the runtime image ships.
FROM builder AS test
RUN apk add --no-cache grep \
 && gnu="$(command -v grep)" \
 && echo "grep on PATH: $gnu" \
 && "$gnu" --version | head -1 \
 && "$gnu" --version | head -1 | grep -qF "GNU grep" \
 || { echo "grep on PATH is not GNU grep:" >&2; command -v grep >&2; apk info -L grep >&2; exit 1; }
RUN TOBEE_GREP_BINS="$(command -v grep)" go test ./...

FROM alpine:3.20

# BusyBox grep has no -I; the image must resolve grep to GNU grep.
RUN apk add --no-cache ca-certificates tzdata grep \
 && echo "grep on PATH: $(command -v grep)" \
 && grep --version | head -1 \
 && grep --version | head -1 | grep -qF "GNU grep" \
 || { echo "the grep package did not put GNU grep on PATH:" >&2; command -v grep >&2; apk info -L grep >&2; exit 1; }

WORKDIR /app

COPY --from=builder /app/tobee .
COPY server/prompts ./prompts

RUN mkdir -p data/memory data/tasks data/scheduler/jobs

CMD ["./tobee"]
