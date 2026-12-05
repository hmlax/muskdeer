PROTO_ROOT := ../../../order-service/proto
SHARED_PROTO_ROOT := ../../../proto
PROTO_FILES := common.proto account.proto order.proto position.proto service.proto
GO_PKG := gitlab.com/himalaya/lukla-go/pb

GO_OPTS := $(foreach f,$(PROTO_FILES) market_rpc.proto,--go_opt=M$(f)=$(GO_PKG))
GRPC_OPTS := $(foreach f,$(PROTO_FILES) market_rpc.proto,--go-grpc_opt=M$(f)=$(GO_PKG))

.PHONY: generate
generate:
	protoc -I $(PROTO_ROOT) -I $(SHARED_PROTO_ROOT) \
		--go_out=./pb --go_opt=paths=source_relative $(GO_OPTS) \
		--go-grpc_out=./pb --go-grpc_opt=paths=source_relative $(GRPC_OPTS) \
		$(addprefix $(PROTO_ROOT)/,$(PROTO_FILES)) $(SHARED_PROTO_ROOT)/market_rpc.proto
	python3 normalize_generated.py

.PHONY: tidy
tidy:
	go mod tidy

.PHONY: test
test:
	go test ./...
