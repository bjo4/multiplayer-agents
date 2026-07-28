.PHONY: test build compose-check sample e2e e2e-down

test:
	go test ./...
	cd web && npm ci --no-audit --no-fund && npm run lint && npm test
	python -m pytest sdk/python

build:
	go build ./cmd/control-plane ./cmd/runtime-worker
	docker build -f web/Dockerfile web

compose-check:
	docker compose config --quiet

sample:
	docker compose --profile sample build
	docker compose up -d

# Brings up the stack together with the end-to-end mock Provider, seeds the
# fixture organization, and runs every flow. Pass FLOWS="session_flow" to run a
# subset.
e2e:
	docker compose --profile sample --profile e2e --profile e2e-images build
	docker compose --profile e2e up -d --wait
	python test/e2e/run_all.py $(FLOWS)

e2e-down:
	docker compose --profile sample --profile e2e --profile e2e-images down -v
