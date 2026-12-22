# syntax=docker/dockerfile:1
FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/gateway .

FROM alpine:3.20
RUN addgroup -S app && adduser -S -G app app
COPY --from=build /out/gateway /usr/local/bin/gateway
USER app
# TLS cert/key are mounted at runtime (TLS_CERT_FILE / TLS_KEY_FILE), never baked in.
EXPOSE 9443 8443 9090
HEALTHCHECK --interval=5s --timeout=3s --retries=12 CMD wget -qO- http://127.0.0.1:9090/healthz >/dev/null || exit 1
ENTRYPOINT ["gateway"]
