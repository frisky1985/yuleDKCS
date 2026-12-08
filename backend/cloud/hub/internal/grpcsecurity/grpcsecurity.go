// Package grpcsecurity 为内部 gRPC 通道提供可验证的调用方身份。
//
// 背景：服务层曾直接读取 incoming metadata 中的 user_id / user_role，
// 而 gRPC 端口一旦可达，任何调用方都能自带 "user_role: admin" 冒充管理员。
// 这里改为：网关用共享密钥对 (uid, role, ts) 做 HMAC 签名，服务端拦截器
// 验签并写入 context；服务层只接受经验证的身份，不再信任裸 metadata。
package grpcsecurity

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	// EnvSecret 是内部 gRPC 共享密钥的环境变量名。
	EnvSecret = "INTERNAL_GRPC_SECRET"

	mdUID  = "x-dk-uid"
	mdRole = "x-dk-role"
	mdTS   = "x-dk-ts"
	mdSig  = "x-dk-sig"

	// 信封有效期窗口，用于限制重放。
	maxClockSkew = 60 * time.Second
)

// 允许的角色白名单。空角色视为 user，未知角色一律拒绝。
var allowedRoles = map[string]bool{
	"user":    true,
	"admin":   true,
	"partner": true,
}

// Identity 是经过签名验证的调用方身份。
type Identity struct {
	UserID string
	Role   string
}

type identityKey struct{}

// IdentityFromContext 返回经验证的身份。ok=false 表示调用未经拦截器验证。
func IdentityFromContext(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(identityKey{}).(Identity)
	return id, ok
}

func payload(uid, role, ts string) string {
	return "v1\n" + uid + "\n" + role + "\n" + ts
}

func signature(secret []byte, uid, role, ts string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(payload(uid, role, ts)))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// AppendToOutgoingContext 给下游调用附加签名身份信封。
// secret 为空时不做任何事（仅用于不经过 gRPC 的单元测试）。
func AppendToOutgoingContext(ctx context.Context, secret []byte, uid, role string) context.Context {
	if len(secret) == 0 {
		return ctx
	}
	if !allowedRoles[role] {
		role = "user"
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	sig := signature(secret, uid, role, ts)
	return metadata.AppendToOutgoingContext(ctx,
		mdUID, uid, mdRole, role, mdTS, ts, mdSig, sig)
}

// verify 校验 metadata 中的身份信封。
func verify(md metadata.MD, secret []byte, now time.Time) (Identity, error) {
	if len(secret) == 0 {
		return Identity{}, status.Error(codes.Internal,
			"internal gRPC secret is not configured — refusing all requests")
	}

	first := func(k string) string {
		v := md.Get(k)
		if len(v) == 0 {
			return ""
		}
		return v[0]
	}

	uid, role, ts, sig := first(mdUID), first(mdRole), first(mdTS), first(mdSig)
	if uid == "" || ts == "" || sig == "" {
		return Identity{}, status.Error(codes.Unauthenticated,
			"missing internal authentication envelope")
	}
	if !allowedRoles[role] {
		return Identity{}, status.Error(codes.Unauthenticated, "invalid role claim")
	}

	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return Identity{}, status.Error(codes.Unauthenticated, "invalid timestamp")
	}
	skew := now.Sub(time.Unix(sec, 0))
	if skew > maxClockSkew || skew < -maxClockSkew {
		return Identity{}, status.Error(codes.Unauthenticated, "authentication envelope expired")
	}

	want := signature(secret, uid, role, ts)
	if subtle.ConstantTimeCompare([]byte(want), []byte(sig)) != 1 {
		return Identity{}, status.Error(codes.Unauthenticated, "invalid authentication signature")
	}

	return Identity{UserID: uid, Role: role}, nil
}

// sanitize 用验签后的身份重建 metadata：
//   - 丢弃调用方自带的 user_id / user_role / x-dk-*（防伪造与多值歧义）
//   - 以经验证的值重新写入 user_id / user_role，供业务层按原有方式读取
//
// 不变式：业务层看到 user_id/user_role，当且仅当它经过了本拦截器。
func sanitize(ctx context.Context, id Identity) context.Context {
	md, _ := metadata.FromIncomingContext(ctx)
	clean := metadata.MD{}
	for k, v := range md {
		switch k {
		case "user_id", "user_role", mdUID, mdRole, mdTS, mdSig:
			continue
		default:
			clean[k] = v
		}
	}
	clean.Set("user_id", id.UserID)
	clean.Set("user_role", id.Role)
	return metadata.NewIncomingContext(ctx, clean)
}

// exemptMethods 免于身份信封校验的方法。
//
// 仅限健康检查：Kubernetes 探针、负载均衡器与运维工具无法携带 HMAC 信封，
// 而该方法只返回 SERVING/NOT_SERVING，不暴露任何业务数据。
// 新增豁免项必须同样满足"无参数、无数据、只读"。
var exemptMethods = map[string]struct{}{
	"/grpc.health.v1.Health/Check": {},
	"/grpc.health.v1.Health/Watch": {},
}

func isExempt(fullMethod string) bool {
	_, ok := exemptMethods[fullMethod]
	return ok
}

// UnaryServerInterceptor 校验身份信封并注入可信身份。
func UnaryServerInterceptor(secret []byte) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler) (interface{}, error) {

		if isExempt(info.FullMethod) {
			return handler(ctx, req)
		}

		md, _ := metadata.FromIncomingContext(ctx)
		id, err := verify(md, secret, time.Now())
		if err != nil {
			return nil, err
		}
		return handler(context.WithValue(sanitize(ctx, id), identityKey{}, id), req)
	}
}

// StreamServerInterceptor 与 UnaryServerInterceptor 等价，用于流式调用。
func StreamServerInterceptor(secret []byte) grpc.StreamServerInterceptor {
	return func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo,
		handler grpc.StreamHandler) error {

		if isExempt(info.FullMethod) {
			return handler(srv, ss)
		}

		md, _ := metadata.FromIncomingContext(ss.Context())
		id, err := verify(md, secret, time.Now())
		if err != nil {
			return err
		}
		return handler(srv, &identifiedStream{
			ServerStream: ss,
			ctx:          context.WithValue(sanitize(ss.Context(), id), identityKey{}, id),
		})
	}
}

type identifiedStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *identifiedStream) Context() context.Context { return s.ctx }

// tokenAuth 为 gRPC 客户端注入身份信封。
// 允许在非 TLS 连接上使用: 该信封用于内部服务间鉴权, 传输加密由部署层负责。
type tokenAuth struct {
	secret []byte
	uid    string
	role   string
}

func (t tokenAuth) GetRequestMetadata(_ context.Context, _ ...string) (map[string]string, error) {
	if len(t.secret) == 0 {
		return nil, fmt.Errorf("internal gRPC secret is empty")
	}
	role := t.role
	if !allowedRoles[role] {
		role = "user"
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	return map[string]string{
		mdUID:  t.uid,
		mdRole: role,
		mdTS:   ts,
		mdSig:  signature(t.secret, t.uid, role, ts),
	}, nil
}

func (t tokenAuth) RequireTransportSecurity() bool { return false }

// PerRPCCredentials 返回供 grpc.WithPerRPCCredentials 使用的客户端凭据。
func PerRPCCredentials(secret []byte, uid, role string) credentials.PerRPCCredentials {
	return tokenAuth{secret: secret, uid: uid, role: role}
}

// GenerateSecret 生成 32 字节随机密钥，用于未显式配置密钥的开发环境。
// 密钥仅存在于进程内，网关与 gRPC 服务共享，外部调用方无法获知。
func GenerateSecret() ([]byte, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return nil, fmt.Errorf("generate internal gRPC secret: %w", err)
	}
	return buf, nil
}

// SecretFromEnv 解析环境变量中的密钥，兼容 32 字节的 hex/base64 明文。
// 返回值可能为空，由调用方决定是否拒绝启动。
func SecretFromEnv(raw string) ([]byte, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	if b, err := hex.DecodeString(raw); err == nil && len(b) >= 16 {
		return b, nil
	}
	if b, err := base64.StdEncoding.DecodeString(raw); err == nil && len(b) >= 16 {
		return b, nil
	}
	if len(raw) < 16 {
		return nil, fmt.Errorf("internal gRPC secret must be at least 16 characters")
	}
	return []byte(raw), nil
}
