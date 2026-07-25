FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/control-plane ./cmd/control-plane \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/runtime-worker ./cmd/runtime-worker

FROM alpine:3.22 AS control-plane
RUN addgroup -S platform && adduser -S -G platform -u 10001 platform
WORKDIR /app
COPY --from=build /out/control-plane /usr/local/bin/control-plane
COPY migrations /app/migrations
USER 10001
EXPOSE 8080
ENTRYPOINT ["control-plane"]

FROM docker:29-cli AS runtime-worker
COPY --from=build /out/runtime-worker /usr/local/bin/runtime-worker
ENTRYPOINT ["runtime-worker"]

