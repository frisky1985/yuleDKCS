package service

import (
	"context"
	"testing"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/frisky1985/yuleDKCS/backend/cloud/hub/api/v1"
	"github.com/frisky1985/yuleDKCS/backend/cloud/hub/internal/adapter"
	"github.com/frisky1985/yuleDKCS/backend/cloud/hub/internal/grpcsecurity"
)

// 生产身份解析只接受拦截器写入 context 的身份：裸 metadata 必须视为未认证。
// 该用例临时恢复真实解析器，验证 TestMain 的覆盖没有掩盖真实语义。
func TestBusinessLayerIgnoresRawMetadata(t *testing.T) {
	orig := identityReader
	identityReader = grpcsecurity.IdentityFromContext
	t.Cleanup(func() { identityReader = orig })

	_, _, err := requireSelf(bindAuthCtx("user-1", "user"), "user-1")
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("raw metadata must not authenticate, got %v", err)
	}
}

// adminCtx 用于业务逻辑测试：管理员可代表任意请求体中的用户，
// 避免每个用例都要构造与被操作对象一致的身份。
func adminCtx() context.Context { return bindAuthCtx("test-admin", "admin") }

// ── requireSelf ──

func TestRequireSelf_NoAuthContext(t *testing.T) {
	_, _, err := requireSelf(context.Background(), "user-1")
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated, got %v", err)
	}
}

func TestRequireSelf_RejectsClaimedOtherUser(t *testing.T) {
	_, _, err := requireSelf(bindAuthCtx("user-2", "user"), "user-1")
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied, got %v", err)
	}
}

func TestRequireSelf_AllowsSelfClaim(t *testing.T) {
	uid, _, err := requireSelf(bindAuthCtx("user-1", "user"), "user-1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if uid != "user-1" {
		t.Fatalf("uid = %q, want user-1", uid)
	}
}

func TestRequireSelf_AllowsEmptyClaim(t *testing.T) {
	uid, _, err := requireSelf(bindAuthCtx("user-1", "user"), "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if uid != "user-1" {
		t.Fatalf("uid = %q, want user-1", uid)
	}
}

func TestRequireSelf_AdminMayActOnBehalf(t *testing.T) {
	uid, _, err := requireSelf(bindAuthCtx("admin-user", "admin"), "user-1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if uid != "user-1" {
		t.Fatalf("uid = %q, want user-1 (admin on behalf)", uid)
	}
}

// ── BindKey IDOR 回归 ──

// 普通用户声明他人 user_id 绑钥必须被拒绝，且不得调用任何厂商适配器。
func TestBindKey_RejectsBindingToOtherUser(t *testing.T) {
	logger := zap.NewNop()
	reg := adapter.NewRegistry(logger)
	a := &convergeAdapter{vendor: "APPLE", protocol: "CCC_DK3", resp: okBindResp("key-1")}
	reg.Register("apple", "CCC_DK3", a)

	km := NewKeyManagementService(reg, logger)
	req := bindReq(pb.PhoneVendor_APPLE, pb.Protocol_CCC_DK3, "user-1")

	_, err := km.BindKey(bindAuthCtx("user-2", "user"), req)
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied, got %v", err)
	}
	if a.calls != 0 {
		t.Fatalf("adapter must not be called, calls=%d", a.calls)
	}
}

// 未认证调用绑钥必须被拒绝。
func TestBindKey_RequiresAuthContext(t *testing.T) {
	logger := zap.NewNop()
	reg := adapter.NewRegistry(logger)
	a := &convergeAdapter{vendor: "APPLE", protocol: "CCC_DK3", resp: okBindResp("key-1")}
	reg.Register("apple", "CCC_DK3", a)

	km := NewKeyManagementService(reg, logger)
	req := bindReq(pb.PhoneVendor_APPLE, pb.Protocol_CCC_DK3, "user-1")

	_, err := km.BindKey(context.Background(), req)
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated, got %v", err)
	}
	if a.calls != 0 {
		t.Fatalf("adapter must not be called, calls=%d", a.calls)
	}
}

// 非归属方不得为他人钥匙创建分享。
func TestCreateShare_RejectsNonOwner(t *testing.T) {
	s := mkKeyShareService(t, true)
	ctx := adminCtx()
	_ = s.keyStore.SetKey(ctx, &KeyRecord{
		KeyID: "key-001", OwnerUserID: "user-1", VehicleID: "VH001",
		Status: "active", AccessBits: PermBitAll,
	})

	_, err := s.CreateShare(bindAuthCtx("user-2", "user"), &pb.CreateShareRequest{
		KeyId:       "key-001",
		FromUserId:  "user-1", // 冒充归属方
		ToVendor:    pb.PhoneVendor_XIAOMI,
		AccessLevel: &pb.AccessLevel{Unlock: true},
	})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied, got %v", err)
	}
}

func TestBindKey_AdminMayBindForOtherUser(t *testing.T) {
	logger := zap.NewNop()
	reg := adapter.NewRegistry(logger)
	reg.Register("apple", "CCC_DK3", &convergeAdapter{
		vendor: "APPLE", protocol: "CCC_DK3", resp: okBindResp("key-9"),
	})

	km := NewKeyManagementService(reg, logger)
	req := bindReq(pb.PhoneVendor_APPLE, pb.Protocol_CCC_DK3, "user-1")

	resp, err := km.BindKey(bindAuthCtx("admin-user", "admin"), req)
	if err != nil {
		t.Fatalf("admin bind failed: %v", err)
	}
	if resp.GetKey().GetKeyId() != "key-9" {
		t.Fatalf("unexpected key id: %q", resp.GetKey().GetKeyId())
	}

	owner, err := km.keyStore.GetKeyOwner(context.Background(), "key-9")
	if err != nil {
		t.Fatalf("key not persisted: %v", err)
	}
	if owner != "user-1" {
		t.Fatalf("owner = %q, want user-1", owner)
	}
}
