.PHONY: help simulate eval eval-gate eval-mock ctxdemo cost route dev worker demo api test vet tidy clean docker-build up down logs

# 本地开发：自动加载 .env（不存在时不报错）；CI 里用环境变量
-include .env
export

# 真实模型评测门禁的阈值（可用环境变量覆盖）
EVAL_MIN_ACCURACY ?= 0.8

help:
	@echo "make simulate - 零依赖跑完整剧本（不需要服务）"
	@echo "make eval     - 离线评测：准确率/延迟/token 成本"
	@echo "make eval-gate- 真实模型评测 + 准确率门禁，结果入档 docs/eval-results/"
	@echo "make eval-mock- 离线桩冒烟（不花 token）"
	@echo "make ctxdemo  - 上下文装配演示（不调用模型）"
	@echo "make cost     - token 台账归因分析"
	@echo "make route    - 意图分流评测"
	@echo "make dev     - 启动本地 Temporal（前台）"
	@echo "make worker  - 启动 worker"
	@echo "make api     - 启动 HTTP 接口"
	@echo "make demo    - 跑端到端剧本"
	@echo "make test    - 全部测试"
	@echo "make vet     - go vet"

simulate:
	go run ./cmd/simulate

dev:
	temporal server start-dev

worker:
	go run ./cmd/worker

api:
	go run ./cmd/api

demo:
	go run ./cmd/demo

eval:
	go run ./cmd/eval

# 真实模型评测 + 门禁（需要 .env / 环境变量里有 LLM_BASE_URL、LLM_MODEL、LLM_API_KEY）
# 结果写入 docs/eval-results/latest.json 入档；低于阈值退出码非 0
eval-gate:
	go run ./cmd/eval -min-accuracy $(EVAL_MIN_ACCURACY) -out docs/eval-results/latest.json

# 离线桩冒烟（不调外部模型），验证评测链路本身
eval-mock:
	go run ./cmd/eval -mock -out docs/eval-results/mock-latest.json

ctxdemo:
	go run ./cmd/ctxdemo

cost:
	go run ./cmd/cost

route:
	go run ./cmd/route

test:
	go test ./...

vet:
	go vet ./...

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

# make check：提交前本地自检（与 CI 一致：格式 + vet + 测试 + 依赖漏洞扫描）
check:
	@test -z "$$(gofmt -l .)" || { echo "gofmt 未通过:"; gofmt -l .; exit 1; }
	go vet ./...
	go test ./...
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

tidy:
	go mod tidy

clean:
	rm -f xtool.db xtool.db-shm xtool.db-wal

docker-build:
	docker build -t xtool-agent-mvp:dev .

up:
	docker compose up --build -d

down:
	docker compose down

logs:
	docker compose logs -f --tail=100
