# syntax=docker/dockerfile:1

# Single-stage build: pure-Go SQLite (modernc.org/sqlite) means no cgo, so the
# binary is static and the runtime image needs nothing but the binary + certs.
FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -ldflags "-s -w" -o /hercules .

FROM gcr.io/distroless/static-debian12
COPY --from=build /hercules /hercules
# DB lives on the mounted volume (see fly.toml). PORT defaults to 8088.
ENV HERCULES_DB=/data/hercules.db
ENV PORT=8080
EXPOSE 8080
ENTRYPOINT ["/hercules"]
