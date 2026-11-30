package grpcbridge

// 生成 gRPC 契约：
//
//	protoc -I . --go_out=. --go_opt=module=MaiGo --go-grpc_out=. --go-grpc_opt=module=MaiGo proto/maigo_plugin/v1/bridge.proto
//
// 需要 protoc 与 protoc-gen-go、protoc-gen-go-grpc：
//
//	go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.36.6
//	go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.5.1
//
//go:generate protoc -I ../../../.. --go_out=../../../.. --go_opt=module=MaiGo --go-grpc_out=../../../.. --go-grpc_opt=module=MaiGo ../../../../proto/maigo_plugin/v1/bridge.proto
