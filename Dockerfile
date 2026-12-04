FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/wbserv ./cmd/wbserv

FROM alpine:3.20
RUN apk add --no-cache ca-certificates
WORKDIR /app
COPY --from=build /out/wbserv /usr/local/bin/wbserv
ENV TZ=Europe/Moscow \
    HTTP_ADDR=0.0.0.0:8080 \
    STOCKS_FILE=/data/exchange/stocks.csv \
    LOG_DIR=/app/logs
EXPOSE 8080
ENTRYPOINT ["wbserv"]
