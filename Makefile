.PHONY: test build compose-check sample e2e e2e-ha e2e-kubernetes e2e-policy e2e-down helm-lint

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

# The mock provider doubles as an OIDC identity provider. Plaintext is only
# tolerated here because the issuer is a container hostname on an internal
# network; never set OIDC_ALLOW_INSECURE_ISSUER in a deployment.
E2E_ENV = OIDC_ISSUER=http://agent-platform-model-mock:8000 \
          OIDC_CLIENT_ID=agent-platform-e2e \
          OIDC_CLIENT_SECRET=e2e-oidc-client-secret \
          OIDC_ALLOW_INSECURE_ISSUER=true \
          OTEL_EXPORTER_OTLP_ENDPOINT=http://trace-collector:4318

# Brings up the stack together with the end-to-end mock Provider, seeds the
# fixture organization, and runs every flow. Pass FLOWS="session_flow" to run a
# subset.
e2e:
	$(E2E_ENV) docker compose --profile sample --profile e2e --profile e2e-images build
	$(E2E_ENV) docker compose --profile e2e up -d --wait
	$(E2E_ENV) python test/e2e/run_all.py $(FLOWS)

# Two Control Planes over one PostgreSQL, NATS, and object store. The worker is
# pointed at the second instance while Agents keep talking to the first, so a
# stdio MCP tool call has to rendezvous across instances to complete.
e2e-ha:
	$(E2E_ENV) docker compose --profile sample --profile e2e --profile e2e-images --profile ha build
	$(E2E_ENV) WORKER_CONTROL_PLANE_URL=http://control-plane-2:8080 \
		docker compose --profile e2e --profile ha up -d --wait
	$(E2E_ENV) python test/e2e/run_all.py seed ha_flow

# Deploys the platform with the Helm chart and runs the suite against it, so
# Agent Sessions run as Pods rather than Docker containers. Needs kubectl,
# helm, and a cluster; see deploy/helm/README.md.
e2e-kubernetes:
	bash test/e2e/kubernetes/run.sh

# Builds a Calico cluster and proves the Agent egress NetworkPolicy is enforced.
# Set KEEP=true to leave the cluster running.
e2e-policy:
	bash test/e2e/kubernetes/policy-check.sh

helm-lint:
	helm lint deploy/helm/agent-platform \
		--set secrets.secretEncryptionKey=lint --set secrets.workerToken=lint \
		--set postgresql.password=lint --set objectStore.secretKey=lint

e2e-down:
	docker compose --profile sample --profile e2e --profile e2e-images --profile ha down -v
