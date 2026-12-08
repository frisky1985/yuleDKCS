package service

import (
	"context"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	hub_error "github.com/frisky1985/yuleDKCS/backend/cloud/hub/internal/error"
)

// requireSelf 校验请求体中声明的用户与已认证身份是否一致，并返回权威 userID。
//
// 背景：多个接口允许请求体携带 user_id/owner_id，若服务层直接采信，调用方即可
// 把钥匙绑定到他人名下、代替他人接受分享、或冒充钥匙归属方下发指令（IDOR）。
// 权威身份只能来自 gRPC 拦截器验签后写入的上下文。
//
// 规则：
//   - 无认证上下文 → Unauthenticated（fail-closed）
//   - 管理员 → 允许代表 claimed 用户操作
//   - 普通用户 → claimed 必须为空或等于自身身份
func requireSelf(ctx context.Context, claimed string) (string, string, error) {
	userID, role := extractUserFromContext(ctx)
	if userID == "" {
		return "", "", status.Error(codes.Unauthenticated, "missing authentication context")
	}

	if isAdminUser(role) {
		if claimed != "" {
			return claimed, role, nil
		}
		return userID, role, nil
	}

	if claimed != "" && claimed != userID {
		return "", "", status.Error(codes.PermissionDenied,
			hub_error.GetErrorMessage(hub_error.ERR_ACCESS_DENIED))
	}
	return userID, role, nil
}
