package service

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"

	pb "github.com/frisky1985/yuleDKCS/backend/cloud/hub/api/v1"
	"github.com/frisky1985/yuleDKCS/backend/cloud/hub/internal/adapter"
)

// bindKeyCore 是密钥绑定的唯一实现入口。
//
// 生产环境实际注册到 gRPC 的是 KeyManagementService；UnifiedKeyService 是
// 协议抽象层的备用入口。两者若各自实现"适配器选择 + 响应校验"，则权益预检、
// 审计与持久化必然分叉，其中一条路径就会成为绕过口。因此适配器选择与响应
// 合法性校验只允许存在于本函数。
func bindKeyCore(ctx context.Context, reg *adapter.Registry, logger *zap.Logger,
	req *pb.BindKeyRequest) (*pb.BindKeyResponse, error) {

	if req == nil {
		return &pb.BindKeyResponse{
			ErrorCode: "BAD_REQUEST",
			ErrorMsg:  "request is nil",
		}, nil
	}

	// 钥匙归属只由认证身份决定：请求体中的 user_id 仅管理员可用于代绑。
	userID, _, err := requireSelf(ctx, req.UserId)
	if err != nil {
		return nil, err
	}
	req.UserId = userID

	if reg == nil {
		return &pb.BindKeyResponse{
			ErrorCode: "ADAPTER_NOT_CONFIGURED",
			ErrorMsg:  "adapter registry not configured",
		}, nil
	}

	vendor := req.Vendor.String()

	// 优先按 vendor+protocol 精确匹配；未命中再按厂商回退。
	a, ok := reg.Get(vendor, req.Protocol.String())
	if !ok {
		a, ok = reg.GetByVendor(vendor)
	}
	if !ok {
		return &pb.BindKeyResponse{
			ErrorCode: "ADAPTER_NOT_FOUND",
			ErrorMsg:  fmt.Sprintf("no adapter for vendor %s", vendor),
		}, nil
	}

	resp, err := a.BindKey(ctx, req)
	if err != nil {
		logger.Error("BindKey adapter error",
			zap.String("vendor", vendor),
			zap.String("protocol", req.Protocol.String()),
			zap.Error(err),
		)
		return &pb.BindKeyResponse{
			ErrorCode: "ADAPTER_ERROR",
			ErrorMsg:  err.Error(),
		}, nil
	}

	// 适配器必须返回可用钥匙标识；空响应视为失败，禁止向下游报告成功。
	if resp == nil || resp.Key == nil || resp.Key.KeyId == "" {
		logger.Error("BindKey adapter returned empty key",
			zap.String("vendor", vendor),
			zap.String("protocol", req.Protocol.String()),
		)
		return &pb.BindKeyResponse{
			ErrorCode: "ADAPTER_INVALID_RESPONSE",
			ErrorMsg:  "adapter returned no key id",
		}, nil
	}

	return resp, nil
}

// persistBoundKey 记录钥匙归属元数据。
// 写入失败不阻断绑定（厂商侧已成功），但必须留下审计痕迹。
func persistBoundKey(ctx context.Context, ks KeyStore, logger *zap.Logger,
	req *pb.BindKeyRequest, resp *pb.BindKeyResponse) {

	if ks == nil || resp == nil || resp.Key == nil {
		return
	}

	rec := &KeyRecord{
		KeyID:       resp.Key.KeyId,
		OwnerUserID: req.UserId,
		VehicleID:   req.VehicleId,
		Vendor:      req.Vendor.String(),
		Status:      KeyStatusActive,
		AccessBits:  accessLevelToBits(req.AccessLevel),
		CreatedAt:   time.Now().UnixMilli(),
	}
	if err := ks.SetKey(ctx, rec); err != nil {
		logger.Error("BindKey: failed to persist key metadata",
			zap.String("key_id", rec.KeyID),
			zap.Error(err),
		)
	}
}
