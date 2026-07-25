.PHONY: test build compose-check sample

test:
	go test ./...

build:
	go build ./cmd/control-plane ./cmd/runtime-worker
	docker build -f web/Dockerfile web

compose-check:
	docker compose config --quiet

sample:
	docker compose --profile sample build
	docker compose up -d

