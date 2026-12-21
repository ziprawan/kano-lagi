# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-w -s" -o /out/bot ./cmd/bot \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-w -s" -o /out/migrate ./cmd/migrate \
 && CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-w -s" -o /out/seed ./cmd/seed

FROM builder AS updater-builder
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-w -s" -o /out/kano-updater ./cmd/updater

FROM scratch AS updater-bin
COPY --from=updater-builder /out/kano-updater /kano-updater

FROM alpine:3

RUN apk add --no-cache ca-certificates tzdata ffmpeg \
 && adduser -D -H -u 10001 kano

WORKDIR /app
COPY --from=builder /out/bot /app/bot
COPY --from=builder /out/migrate /app/migrate
COPY --from=builder /out/seed /app/seed

USER kano

ENTRYPOINT ["/app/bot"]
