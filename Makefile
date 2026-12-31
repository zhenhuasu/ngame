# 本地开发辅助入口。生产使用 deploy/k8s 或自有 CI。
SERVICES := gateway account player config battle rank presence inventory mail payment wallet shop analytics admin social arena

.PHONY: build test vet proto tidy up up-middleware phase2-up down up-observability obs-up obs-down run-% smoke k8s-apply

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

# 重新生成 protobuf 代码。需要 protoc、protoc-gen-go、protoc-gen-go-grpc 在 PATH 中。
proto:
	PATH="$$(go env GOPATH)/bin:$$PATH" protoc -I api/proto \
		--go_out=api/gen/go --go_opt=paths=source_relative \
		--go-grpc_out=api/gen/go --go-grpc_opt=paths=source_relative \
		api/proto/common/v1/common.proto \
		api/proto/account/v1/account.proto \
		api/proto/player/v1/player.proto \
		api/proto/config/v1/config.proto \
		api/proto/config/v1/config_admin.proto \
		api/proto/battle/v1/battle.proto \
		api/proto/rank/v1/rank.proto \
		api/proto/presence/v1/presence.proto \
		api/proto/inventory/v1/inventory.proto \
		api/proto/mail/v1/mail.proto \
		api/proto/payment/v1/payment.proto \
		api/proto/wallet/v1/wallet.proto \
		api/proto/shop/v1/shop.proto \
		api/proto/admin/v1/admin.proto \
		api/proto/social/v1/social.proto \
		api/proto/arena/v1/arena.proto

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
