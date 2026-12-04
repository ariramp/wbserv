FROM golang:1.24-alpine AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/wbserv ./cmd/wbserv

# The runtime image installs nothing from the network: CA certificates are
# copied from the build stage, time zones are embedded in the binary.
FROM alpine:3.20
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
WORKDIR /app
COPY --from=build /out/wbserv /usr/local/bin/wbserv
ENV TZ=Europe/Moscow \
    HTTP_ADDR=0.0.0.0:8080 \
    STOCKS_FILE=/data/exchange/stocks.csv \
    LOG_DIR=/app/logs
EXPOSE 8080
ENTRYPOINT ["wbserv"]
