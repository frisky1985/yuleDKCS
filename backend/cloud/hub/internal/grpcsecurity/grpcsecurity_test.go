package grpcsecurity

import (
	"context"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

var testSecret = []byte("0123456789abcdef0123456789abcdef")

func incomingCtx(uid, role string, ts string, sig string) context.Context {
	md := metadata.MD{}
	if uid != "" {
		md.Set(mdUID, uid)
	}
	if role != "" {
		md.Set(mdRole, role)
	}
	if ts != "" {
		md.Set(mdTS, ts)
	}
	if sig != "" {
		md.Set(mdSig, sig)
	}
	return metadata.NewIncomingContext(context.Background(), md)
}

// invoke 用给定 context 跑一次 unary 拦截器。
func invoke(ctx context.Context, secret []byte) (Identity, error) {
	var got Identity
	var seen bool
	_, err := UnaryServerInterceptor(secret)(ctx, nil, &grpc.UnaryServerInfo{},
		func(ctx context.Context, _ interface{}) (interface{}, error) {
			got, seen = IdentityFromContext(ctx)
			return nil, nil
		})
	if err != nil {
		return Identity{}, err
	}
	if !seen {
		return Identity{}, status.Error(codes.Internal, "identity not injected")
	}
	return got, nil
}

func TestValidEnvelopeAccepted(t *testing.T) {
	ts := time.Now().Unix()
	sig := signature(testSecret, "u-1", "admin", itoa(ts))

	got, err := invoke(incomingCtx("u-1", "admin", itoa(ts), sig), testSecret)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.UserID != "u-1" || got.Role != "admin" {
		t.Fatalf("identity = %+v, want u-1/admin", got)
	}
}

func TestMissingEnvelopeRejected(t *testing.T) {
	_, err := invoke(incomingCtx("", "", "", ""), testSecret)
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("code = %v, want Unauthenticated", status.Code(err))
	}
}

// 这是本次修复的核心回归用例: 伪造 role 但不持有密钥必须失败。
func TestForgedAdminRoleRejected(t *testing.T) {
	ts := itoa(time.Now().Unix())
	sig := signature(testSecret, "u-1", "user", ts) // 用 user 身份签名

	_, err := invoke(incomingCtx("u-1", "admin", ts, sig), testSecret)
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("code = %v, want Unauthenticated", status.Code(err))
	}
}

func TestExpiredEnvelopeRejected(t *testing.T) {
	old := itoa(time.Now().Add(-10 * time.Minute).Unix())
	sig := signature(testSecret, "u-1", "user", old)

	_, err := invoke(incomingCtx("u-1", "user", old, sig), testSecret)
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("code = %v, want Unauthenticated", status.Code(err))
	}
}

func TestUnknownRoleRejected(t *testing.T) {
	ts := itoa(time.Now().Unix())
	sig := signature(testSecret, "u-1", "superuser", ts)

	_, err := invoke(incomingCtx("u-1", "superuser", ts, sig), testSecret)
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("code = %v, want Unauthenticated", status.Code(err))
	}
}

// 未配置密钥时禁止放行, 而不是退化为"无鉴权"。
func TestEmptySecretFailsClosed(t *testing.T) {
	ts := itoa(time.Now().Unix())
	sig := signature(nil, "u-1", "user", ts)

	_, err := invoke(incomingCtx("u-1", "user", ts, sig), nil)
	if status.Code(err) != codes.Internal {
		t.Fatalf("code = %v, want Internal", status.Code(err))
	}
}

// 原始 user_id/user_role 必须被验签后的值覆盖, 不能残留调用方伪造值。
func TestRawIdentityMetadataOverwritten(t *testing.T) {
	ts := itoa(time.Now().Unix())
	sig := signature(testSecret, "u-1", "user", ts)

	ctx := incomingCtx("u-1", "user", ts, sig)
	md, _ := metadata.FromIncomingContext(ctx)
	md.Set("user_role", "admin")
	md.Set("user_id", "victim")

	called := false
	_, err := UnaryServerInterceptor(testSecret)(
		metadata.NewIncomingContext(context.Background(), md),
		nil, &grpc.UnaryServerInfo{},
		func(ctx context.Context, _ interface{}) (interface{}, error) {
			called = true
			out, _ := metadata.FromIncomingContext(ctx)
			if got := out.Get("user_role"); len(got) != 1 || got[0] != "user" {
				t.Fatalf("user_role = %v, want [user]", got)
			}
			if got := out.Get("user_id"); len(got) != 1 || got[0] != "u-1" {
				t.Fatalf("user_id = %v, want [u-1]", got)
			}
			return nil, nil
		})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !called {
		t.Fatal("handler not called")
	}
}

func TestSecretFromEnv(t *testing.T) {
	if s, err := SecretFromEnv(""); err != nil || s != nil {
		t.Fatalf("empty env: got %v, %v", s, err)
	}
	if s, err := SecretFromEnv("short"); err == nil || s != nil {
		t.Fatalf("short secret must be rejected: got %v, %v", s, err)
	}
	if s, err := SecretFromEnv("0123456789abcdef0123"); err != nil || len(s) == 0 {
		t.Fatalf("plain secret rejected: %v", err)
	}
}

func itoa(v int64) string {
	// 避免额外引入 strconv 仅用于测试可读性
	const digits = "0123456789"
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = digits[v%10]
		v /= 10
	}
	return string(buf[i:])
}
