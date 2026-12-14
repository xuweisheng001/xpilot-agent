.PHONY: help simulate eval dev worker demo api test vet tidy clean

help:
	@echo "make simulate - 零依赖跑完整剧本（不需要服务）"
	@echo "make eval     - 离线评测：准确率/延迟/token 成本"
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

test:
	go test ./...

vet:
	go vet ./...

tidy:
	go mod tidy

clean:
	rm -f xtool.db xtool.db-shm xtool.db-wal
