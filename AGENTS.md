# AGENTS.md

Go 寫的 agent 執行平台：control plane + runtime worker，外加 web 前端與 Python SDK。
貢獻流程見 [CONTRIBUTING.md](CONTRIBUTING.md)，安全問題見 [SECURITY.md](SECURITY.md)。
本檔只補上 agent 特別容易踩錯的部分。

## 這是三語言 repo

改動範圍決定要跑哪些測試。`make test` 會全部跑一遍：

```sh
go test ./...                                        # Go
cd web && npm ci --no-audit --no-fund && npm run lint && npm test   # 前端
python -m pytest sdk/python                          # Python SDK
```

改了 Go 就跑 `go vet ./...` 加 `go test ./...`。只改前端不用跑 Go 測試。

## broker 測試需要 NATS

`internal/broker/` 的測試會實連 NATS —— 跨連線投遞是高可用性的基礎，
所以 CI 選擇實跑而不是跳過。本機要跑：

```sh
docker run --rm -d -p 4222:4222 nats:2.11-alpine
NATS_URL=nats://localhost:4222 go test ./internal/broker/
NATS_URL=nats://localhost:4222 go test -race ./internal/broker/   # CI 會跑 race detector
```

broker 從一個 goroutine 發布到訂閱者 channel，這條路徑的 data race 是真實風險，
動到它就要跑 `-race`。

## migrations 只能新增，不能修改

`migrations/` 是編號遞增的 SQL（目前到 `010_trace_context.sql`）。
**已存在的 migration 檔一律不可編輯** —— 已部署的環境不會重跑它。
schema 要改就加一個新編號的檔案。

## 相容性是硬要求

公開的 Agent Protocol 與 Manifest 在同一個 released API version 內
**必須維持向後相容**。動到這些之前先開 issue 討論：

- `api/openapi.yaml`
- `schemas/agent-manifest.schema.json`
- `docs/agent-protocol.md`

## e2e 很貴，不要順手跑

`make e2e` 會 build 並拉起整套 docker compose（含 mock provider、trace collector），
`make e2e-kubernetes` 與 `make e2e-policy` 還需要真實叢集。這些是刻意手動觸發的，
CI 用 `workflow_dispatch` 閘門控制。**除非被明確要求，不要執行。**

跑完記得 `make e2e-down` 清乾淨（帶 `-v`，會刪 volume）。

要跑子集：`make e2e FLOWS="session_flow"`

## 密鑰

- 本機設定從 `.env.example` 複製，`.env` 已被 gitignore。**不要提交任何真實憑證。**
- `OIDC_ALLOW_INSECURE_ISSUER=true` **只在 e2e 出現**，因為 issuer 是內部網路上的
  容器主機名。任何部署設定裡都不該有它。
- Helm chart 的 secret 值在 `make helm-lint` 裡是佔位字串，不是真值。

## commit

需要 DCO 簽署：`git commit -s`（產生 `Signed-off-by:`）。
