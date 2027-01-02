# 本地开发辅助入口。生产使用 deploy/k8s 或自有 CI。
SERVICES := gateway account player config battle rank presence inventory mail payment wallet shop analytics admin social arena

.PHONY: build test vet proto proto-breaking proto-check validate-configs tools tidy up up-middleware phase2-up down up-observability obs-up obs-down run-% smoke k8s-apply

build:
	go build ./...
	cd engine && go build ./...

test:
	go test ./...
	cd engine && go test ./... -count=1

vet:
	go vet ./...
	cd engine && go vet ./...

tidy:
	go mod tidy
	cd engine && go mod tidy

# protobuf 工具链固定版本：生成与破坏性检查统一使用 buf，避免依赖本机 protoc 版本。
BUF_VERSION ?= v1.76.0
PROTOC_GEN_GO_VERSION ?= v1.36.12
PROTOC_GEN_GO_GRPC_VERSION ?= v1.6.2
BIN_DIR := $(CURDIR)/bin
BUF := $(BIN_DIR)/buf
# buf breaking 对比基准；PR 检查时以 origin/main 为准，可用 BREAKING_AGAINST 覆盖。
BREAKING_AGAINST ?= .git\#branch=origin/main

# 安装锁定版本的 buf 与 protoc 插件到 bin/（已加入 .gitignore）。
tools:
	GOBIN=$(BIN_DIR) go install github.com/bufbuild/buf/cmd/buf@$(BUF_VERSION)
	GOBIN=$(BIN_DIR) go install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)
	GOBIN=$(BIN_DIR) go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(PROTOC_GEN_GO_GRPC_VERSION)

# 重新生成 protobuf 代码（按 buf.yaml 扫描 api/proto，buf.gen.yaml 输出到 api/gen/go）。
proto: tools
	PATH="$(BIN_DIR):$$PATH" $(BUF) generate

# 检查 proto 契约只增不改（破坏性变更直接失败）。
proto-breaking: tools
	$(BUF) breaking --against '$(BREAKING_AGAINST)'

# 校验生成物与 proto 源一致：重新生成后 api/gen/go 不得出现任何改动。
proto-check: tools
	$(MAKE) proto
	@if [ -n "$$(git status --porcelain -- api/gen/go)" ]; then \
		echo "api/gen/go is out of date; run make proto and commit generated files"; \
		git diff -- api/gen/go; \
		exit 1; \
	fi

# 校验 configs/ 与 deploy/ 下全部 YAML/JSON 文件语法。
validate-configs:
	go test ./pkg/config -run TestYAMLAndJSONConfigsValid -count=1

up:
	docker compose -f deploy/docker-compose.yml up -d --build

up-middleware:
	docker compose -f deploy/docker-compose.yml up -d mysql redis etcd nats

# 启动阶段二可选中间件（Kafka + ClickHouse）；配合 MQ_DRIVER=kafka/CLICKHOUSE_ENABLED=true 使用
phase2-up:
	docker compose -f deploy/docker-compose.yml --profile phase2 up -d kafka clickhouse

# 启动完整栈 + Prometheus/Tempo/Grafana（Grafana :3000，Prometheus :9090，Tempo :3200）
up-observability:
	docker compose -f deploy/docker-compose.yml --profile observability up -d

down:
	docker compose -f deploy/docker-compose.yml --profile observability down

# 常用别名：obs-up 启动含监控栈的完整环境；obs-down 停止并清理全部容器
obs-up: up-observability
obs-down: down

# 本地直接运行某个服务：make run-account
run-%:
	go run ./cmd/$* -config configs/local/$*.yaml

# 端到端冒烟（需先启动中间件与全部业务服务，详见 README）
smoke:
	go run ./cmd/smoke -gateway http://127.0.0.1:8080

k8s-apply:
	kubectl apply -f deploy/k8s/namespace.yaml
	kubectl apply -f deploy/k8s/configmap.yaml
	kubectl apply -f deploy/k8s/secret.yaml
	kubectl apply -f deploy/k8s/deployments.yaml
	kubectl apply -f deploy/k8s/services.yaml
	kubectl apply -f deploy/k8s/hpa.yaml
	kubectl apply -f deploy/k8s/poddisruptionbudgets.yaml
