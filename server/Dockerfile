# The Go server on its own, for measuring it next to the Python image (server/parity/bench.sh). Not deployed anywhere.
FROM golang:1.27.5-alpine3.25 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /api ./cmd/api && CGO_ENABLED=0 go build -trimpath -o /load ./parity/load

FROM scratch AS load
COPY --from=build /load /load
USER 10001:10001
ENTRYPOINT ["/load"]

FROM scratch AS api
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /api /api
USER 10001:10001
EXPOSE 8000
ENTRYPOINT ["/api", "-addr", "0.0.0.0:8000"]
