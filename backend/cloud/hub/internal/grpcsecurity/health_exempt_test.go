package grpcsecurity

import (
	"context"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"
)

type probeAPI interface{}

// probeDesc 注册一个最小的非豁免方法，用于验证业务调用仍需身份信封。
// 注意：服务处理器必须自行调用 interceptor，这与 protoc 生成代码的行为一致；
// 若忽略该参数，拦截器会被绕过（本测试同时也守住了这一点）。
var probeDesc = grpc.ServiceDesc{
	ServiceName: "dkcs.test.Probe",
	HandlerType: (*probeAPI)(nil),
	Methods: []grpc.MethodDesc{
		{
			MethodName: "Ping",
			Handler: func(srv interface{}, ctx context.Context, dec func(interface{}) error, interceptor grpc.UnaryServerInterceptor) (interface{}, error) {
				in := new(emptypb.Empty)
				if err := dec(in); err != nil {
					return nil, err
				}
				if interceptor == nil {
					return new(emptypb.Empty), nil
				}
				info := &grpc.UnaryServerInfo{Server: srv, FullMethod: "/dkcs.test.Probe/Ping"}
				handler := func(context.Context, interface{}) (interface{}, error) {
					return new(emptypb.Empty), nil
				}
				return interceptor(ctx, in, info, handler)
			},
		},
	},
}

func startProbeServer(t *testing.T, secret []byte) (healthpb.HealthClient, *grpc.ClientConn) {
	t.Helper()

	lis := bufconn.Listen(1024 * 1024)
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(UnaryServerInterceptor(secret)))
	srv.RegisterService(&probeDesc, struct{}{})

	healthSrv := health.NewServer()
	healthSrv.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(srv, healthSrv)

	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	return healthpb.NewHealthClient(conn), conn
}

// 健康检查必须无需身份信封即可通过，否则 kubelet 探针将永远失败。
func TestHealthCheckExemptFromAuth(t *testing.T) {
	client, _ := startProbeServer(t, []byte("unit-test-secret"))

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	resp, err := client.Check(ctx, &healthpb.HealthCheckRequest{})
	if err != nil {
		t.Fatalf("health check should not require auth: %v", err)
	}
	if resp.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("unexpected status: %v", resp.GetStatus())
	}
}

// 豁免只针对健康检查，业务方法仍必须携带有效信封。
func TestBusinessMethodStillRequiresAuth(t *testing.T) {
	_, conn := startProbeServer(t, []byte("unit-test-secret"))

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	err := conn.Invoke(ctx, "/dkcs.test.Probe/Ping", &healthpb.HealthCheckRequest{}, &healthpb.HealthCheckResponse{})
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated, got %v", err)
	}
}

// 携带有效信封时业务方法应放行，证明豁免逻辑没有误伤正常链路。
func TestBusinessMethodAllowedWithEnvelope(t *testing.T) {
	secret := []byte("unit-test-secret")
	_, conn := startProbeServer(t, secret)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	ctx = AppendToOutgoingContext(ctx, secret, "u-1", "user")
	err := conn.Invoke(ctx, "/dkcs.test.Probe/Ping", &healthpb.HealthCheckRequest{}, &healthpb.HealthCheckResponse{})
	if err != nil {
		t.Fatalf("expected success with valid envelope, got %v", err)
	}
}
