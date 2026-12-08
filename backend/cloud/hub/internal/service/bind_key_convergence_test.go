package service

import (
	"context"
	"errors"
	"testing"

	"go.uber.org/zap"
	"google.golang.org/grpc/metadata"

	pb "github.com/frisky1985/yuleDKCS/backend/cloud/hub/api/v1"
	"github.com/frisky1985/yuleDKCS/backend/cloud/hub/internal/adapter"
)

// bindAuthCtx 模拟拦截器验签后写入上下文的身份。
func bindAuthCtx(userID, role string) context.Context {
	md := metadata.New(map[string]string{"user_id": userID, "user_role": role})
	return metadata.NewIncomingContext(context.Background(), md)
}

// convergeAdapter 是仅用于本测试的适配器桩，记录调用次数与返回值。
type convergeAdapter struct {
	vendor   string
	protocol string
	calls    int
	resp     *pb.BindKeyResponse
	err      error
}

func (a *convergeAdapter) Vendor() string   { return a.vendor }
func (a *convergeAdapter) Protocol() string { return a.protocol }

func (a *convergeAdapter) BindKey(_ context.Context, _ *pb.BindKeyRequest) (*pb.BindKeyResponse, error) {
	a.calls++
	return a.resp, a.err
}

func (a *convergeAdapter) UnbindKey(_ context.Context, _ string) error { return nil }
func (a *convergeAdapter) RevokeNotify(_ context.Context, _, _ string) error {
	return nil
}
func (a *convergeAdapter) ShareKey(_ context.Context, _ *pb.CreateShareRequest) (*pb.CreateShareResponse, error) {
	return &pb.CreateShareResponse{}, nil
}
func (a *convergeAdapter) AcceptShare(_ context.Context, _ *pb.AcceptShareRequest) (*pb.AcceptShareResponse, error) {
	return &pb.AcceptShareResponse{}, nil
}
func (a *convergeAdapter) Notify(_ context.Context, _ string, _ *pb.VehicleStatusUpdate) error {
	return nil
}
func (a *convergeAdapter) HealthCheck(_ context.Context) (*pb.AdapterStatus, error) {
	return &pb.AdapterStatus{Healthy: true}, nil
}

func okBindResp(keyID string) *pb.BindKeyResponse {
	return &pb.BindKeyResponse{Key: &pb.DigitalKey{KeyId: keyID}}
}

func bindReq(vendor pb.PhoneVendor, protocol pb.Protocol, user string) *pb.BindKeyRequest {
	return &pb.BindKeyRequest{
		UserId:    user,
		VehicleId: "vehicle-1",
		DeviceId:  "device-1",
		Vendor:    vendor,
		Protocol:  protocol,
	}
}

// 两条入口对同一适配器必须产出完全相同的结果。
func TestBindKeyConvergence_SameResultAndPersist(t *testing.T) {
	logger := zap.NewNop()
	reg := adapter.NewRegistry(logger)
	a := &convergeAdapter{vendor: "APPLE", protocol: "CCC_DK3", resp: okBindResp("key-1")}
	reg.Register("apple", "CCC_DK3", a)

	km := NewKeyManagementService(reg, logger)
	uk := NewUnifiedKeyService(reg, logger)
	req := bindReq(pb.PhoneVendor_APPLE, pb.Protocol_CCC_DK3, "user-1")

	kmResp, err := km.BindKey(bindAuthCtx("user-1", "user"), req)
	if err != nil {
		t.Fatalf("KeyManagement.BindKey error: %v", err)
	}
	ukResp, err := uk.BindKey(bindAuthCtx("user-1", "user"), req)
	if err != nil {
		t.Fatalf("UnifiedKey.BindKey error: %v", err)
	}

	if kmResp.GetKey().GetKeyId() != "key-1" || ukResp.GetKey().GetKeyId() != "key-1" {
		t.Fatalf("divergent key id: km=%q uk=%q",
			kmResp.GetKey().GetKeyId(), ukResp.GetKey().GetKeyId())
	}
	if kmResp.ErrorCode != "" || ukResp.ErrorCode != "" {
		t.Fatalf("unexpected error codes: km=%q uk=%q", kmResp.ErrorCode, ukResp.ErrorCode)
	}
	if a.calls != 2 {
		t.Fatalf("adapter calls = %d, want 2", a.calls)
	}

	// 两条路径都必须落库，否则权限校验会因入口不同而漂移。
	for _, svc := range []KeyStore{km.keyStore, uk.keyStore} {
		owner, err := svc.GetKeyOwner(context.Background(), "key-1")
		if err != nil {
			t.Fatalf("key not persisted: %v", err)
		}
		if owner != "user-1" {
			t.Fatalf("owner = %q, want user-1", owner)
		}
	}
}

// 无适配器时两条路径都必须返回同一错误码，且不得调用任何适配器。
func TestBindKeyConvergence_UnknownVendor(t *testing.T) {
	logger := zap.NewNop()
	reg := adapter.NewRegistry(logger)

	km := NewKeyManagementService(reg, logger)
	uk := NewUnifiedKeyService(reg, logger)
	req := bindReq(pb.PhoneVendor_APPLE, pb.Protocol_CCC_DK3, "user-1")

	kmResp, _ := km.BindKey(bindAuthCtx("user-1", "user"), req)
	ukResp, _ := uk.BindKey(bindAuthCtx("user-1", "user"), req)

	if kmResp.ErrorCode != "ADAPTER_NOT_FOUND" || ukResp.ErrorCode != "ADAPTER_NOT_FOUND" {
		t.Fatalf("error codes: km=%q uk=%q, want ADAPTER_NOT_FOUND both",
			kmResp.ErrorCode, ukResp.ErrorCode)
	}
}

// 适配器返回空钥匙时必须统一拒绝，不能一条成功一条 panic。
func TestBindKeyConvergence_EmptyKeyRejected(t *testing.T) {
	logger := zap.NewNop()

	cases := []struct {
		name string
		resp *pb.BindKeyResponse
	}{
		{"nil response", nil},
		{"nil key", &pb.BindKeyResponse{}},
		{"empty key id", &pb.BindKeyResponse{Key: &pb.DigitalKey{}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := adapter.NewRegistry(logger)
			reg.Register("apple", "CCC_DK3", &convergeAdapter{
				vendor: "APPLE", protocol: "CCC_DK3", resp: tc.resp,
			})

			km := NewKeyManagementService(reg, logger)
			uk := NewUnifiedKeyService(reg, logger)
			req := bindReq(pb.PhoneVendor_APPLE, pb.Protocol_CCC_DK3, "user-1")

			kmResp, _ := km.BindKey(bindAuthCtx("user-1", "user"), req)
			ukResp, _ := uk.BindKey(bindAuthCtx("user-1", "user"), req)

			if kmResp.ErrorCode != "ADAPTER_INVALID_RESPONSE" ||
				ukResp.ErrorCode != "ADAPTER_INVALID_RESPONSE" {
				t.Fatalf("error codes: km=%q uk=%q, want ADAPTER_INVALID_RESPONSE both",
					kmResp.ErrorCode, ukResp.ErrorCode)
			}
		})
	}
}

// 适配器报错时两条路径返回同一错误码。
func TestBindKeyConvergence_AdapterError(t *testing.T) {
	logger := zap.NewNop()
	reg := adapter.NewRegistry(logger)
	reg.Register("apple", "CCC_DK3", &convergeAdapter{
		vendor: "APPLE", protocol: "CCC_DK3", err: errors.New("vendor timeout"),
	})

	km := NewKeyManagementService(reg, logger)
	uk := NewUnifiedKeyService(reg, logger)
	req := bindReq(pb.PhoneVendor_APPLE, pb.Protocol_CCC_DK3, "user-1")

	kmResp, _ := km.BindKey(bindAuthCtx("user-1", "user"), req)
	ukResp, _ := uk.BindKey(bindAuthCtx("user-1", "user"), req)

	if kmResp.ErrorCode != "ADAPTER_ERROR" || ukResp.ErrorCode != "ADAPTER_ERROR" {
		t.Fatalf("error codes: km=%q uk=%q, want ADAPTER_ERROR both",
			kmResp.ErrorCode, ukResp.ErrorCode)
	}
}

// 指定协议时必须精确命中，不能退化为"同厂商第一个适配器"。
func TestBindKeyConvergence_ProtocolRouting(t *testing.T) {
	logger := zap.NewNop()
	reg := adapter.NewRegistry(logger)

	ccc := &convergeAdapter{vendor: "APPLE", protocol: "CCC_DK3", resp: okBindResp("key-ccc")}
	iccoa := &convergeAdapter{vendor: "APPLE", protocol: "ICCOA_DK40", resp: okBindResp("key-iccoa")}
	reg.Register("apple", "CCC_DK3", ccc)
	reg.Register("apple", "ICCOA_DK40", iccoa)

	km := NewKeyManagementService(reg, logger)
	req := bindReq(pb.PhoneVendor_APPLE, pb.Protocol_ICCOA_DK40, "user-1")

	resp, _ := km.BindKey(bindAuthCtx("user-1", "user"), req)

	if resp.GetKey().GetKeyId() != "key-iccoa" {
		t.Fatalf("key id = %q, want key-iccoa", resp.GetKey().GetKeyId())
	}
	if iccoa.calls != 1 || ccc.calls != 0 {
		t.Fatalf("calls: iccoa=%d ccc=%d, want 1/0", iccoa.calls, ccc.calls)
	}
}
