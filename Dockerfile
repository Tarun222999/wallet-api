FROM golang:1.25-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=1 go build -trimpath -o /out/wallet-api .

FROM debian:bookworm-slim
WORKDIR /app
RUN mkdir -p /data
COPY --from=build /out/wallet-api /usr/local/bin/wallet-api
ENV PORT=8080 DB_PATH=/data/wallet.db
EXPOSE 8080
CMD ["wallet-api"]
