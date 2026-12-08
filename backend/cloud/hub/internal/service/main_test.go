package service

import (
	"context"
	"os"
	"testing"

	"google.golang.org/grpc/metadata"

	"github.com/frisky1985/yuleDKCS/backend/cloud/hub/internal/grpcsecurity"
)

// TestMain 覆盖身份解析器。
//
// 生产实现只认 gRPC 拦截器写入 context 的签名身份；单元测试不经过拦截器，
// 因此这里改用 metadata 模拟"已验签并重建 metadata"后的状态。
// 该覆盖仅存在于 _test.go，不影响运行时行为。
func TestMain(m *testing.M) {
	identityReader = func(ctx context.Context) (grpcsecurity.Identity, bool) {
		md, ok := metadata.FromIncomingContext(ctx)
		if !ok {
			return grpcsecurity.Identity{}, false
		}
		var id grpcsecurity.Identity
		if v := md.Get("user_id"); len(v) > 0 {
			id.UserID = v[0]
		}
		if v := md.Get("user_role"); len(v) > 0 {
			id.Role = v[0]
		}
		return id, id.UserID != ""
	}
	os.Exit(m.Run())
}
