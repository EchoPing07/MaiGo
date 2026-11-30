package grpcbridge

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	pluginv1 "MaiGo/internal/plugin_runtime/grpcbridge/pb"
)

const authorizationHeader = "authorization"

// generateSessionToken 生成 32 字节随机一次性会话令牌。
func generateSessionToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("生成 Bridge 会话令牌失败: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

func bearerTokenFromContext(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	values := md.Get(authorizationHeader)
	if len(values) == 0 {
		return ""
	}
	value := strings.TrimSpace(values[0])
	const prefix = "bearer "
	if len(value) > len(prefix) && strings.EqualFold(value[:len(prefix)], prefix) {
		return strings.TrimSpace(value[len(prefix):])
	}
	return value
}

func tokenMatches(expected, actual string) bool {
	if expected == "" || actual == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(actual)) == 1
}

// streamAuthInterceptor 校验 Connect 流的 Bearer 令牌。
func (s *Server) streamAuthInterceptor(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	if info.FullMethod != pluginv1.PluginBridgeService_Connect_FullMethodName {
		return handler(srv, stream)
	}
	if !tokenMatches(s.token, bearerTokenFromContext(stream.Context())) {
		return status.Error(codes.Unauthenticated, "Bridge 会话令牌无效")
	}
	return handler(srv, stream)
}
