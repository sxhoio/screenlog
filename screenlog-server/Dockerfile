# syntax=docker/dockerfile:1

FROM golang:1.26-alpine AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/screenlog-server ./cmd/screenlog-server

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata \
 && adduser -D -H -u 10001 -s /sbin/nologin screenlog \
 && mkdir -p /data \
 && chown -R screenlog:screenlog /data

COPY --from=builder /out/screenlog-server /usr/local/bin/screenlog-server

USER screenlog
VOLUME ["/data"]
EXPOSE 48080

ENV SCREENLOG_LISTEN_ADDR=0.0.0.0:48080 \
    SCREENLOG_DATA_DIR=/data \
    SCREENLOG_ENABLE_WEB_UI=true

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
  CMD wget -q -O /dev/null http://127.0.0.1:48080/healthz || exit 1

ENTRYPOINT ["/usr/local/bin/screenlog-server"]
CMD ["serve"]
