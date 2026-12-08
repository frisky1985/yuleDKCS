package main

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// grpcTLSConfig 同时提供服务端与客户端选项。
// 网关与 gRPC 服务同进程，因此两侧必须在同一处加载配置，避免证书/CA 不一致。
type grpcTLSConfig struct {
	serverOption grpc.ServerOption
	dialOption   grpc.DialOption
}

// loadGRPCTLS 从环境变量加载内部 gRPC 的 mTLS 配置。
//
//	GRPC_TLS_CERT_FILE         服务端证书（PEM）
//	GRPC_TLS_KEY_FILE          服务端私钥（PEM）
//	GRPC_TLS_CLIENT_CA_FILE    用于校验客户端证书的 CA（PEM）
//	GRPC_TLS_CLIENT_CERT_FILE  可选：网关作为客户端使用的证书，缺省复用服务端证书
//	GRPC_TLS_CLIENT_KEY_FILE   可选：对应的客户端私钥
//	GRPC_TLS_SERVER_NAME       可选：客户端校验的服务端名称，默认 localhost
//
// 三项服务端变量全空时返回 (nil, nil)，表示未配置 mTLS。
// 只配置了一部分则视为配置错误——绝不静默退化为明文。
func loadGRPCTLS() (*grpcTLSConfig, error) {
	certFile := strings.TrimSpace(os.Getenv("GRPC_TLS_CERT_FILE"))
	keyFile := strings.TrimSpace(os.Getenv("GRPC_TLS_KEY_FILE"))
	caFile := strings.TrimSpace(os.Getenv("GRPC_TLS_CLIENT_CA_FILE"))

	if certFile == "" && keyFile == "" && caFile == "" {
		return nil, nil
	}
	if certFile == "" || keyFile == "" || caFile == "" {
		return nil, fmt.Errorf(
			"gRPC mTLS is partially configured: GRPC_TLS_CERT_FILE, GRPC_TLS_KEY_FILE and GRPC_TLS_CLIENT_CA_FILE must all be set")
	}

	serverCert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("load gRPC server keypair: %w", err)
	}

	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("read gRPC client CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("no valid certificates found in %s", caFile)
	}

	// 网关侧的客户端证书：优先使用独立证书，否则复用服务端证书
	// （要求该证书同时包含 serverAuth 与 clientAuth 用途）。
	clientCert := serverCert
	if cc := strings.TrimSpace(os.Getenv("GRPC_TLS_CLIENT_CERT_FILE")); cc != "" {
		ck := strings.TrimSpace(os.Getenv("GRPC_TLS_CLIENT_KEY_FILE"))
		if ck == "" {
			return nil, fmt.Errorf("GRPC_TLS_CLIENT_CERT_FILE requires GRPC_TLS_CLIENT_KEY_FILE")
		}
		clientCert, err = tls.LoadX509KeyPair(cc, ck)
		if err != nil {
			return nil, fmt.Errorf("load gRPC client keypair: %w", err)
		}
	}

	serverName := strings.TrimSpace(os.Getenv("GRPC_TLS_SERVER_NAME"))
	if serverName == "" {
		serverName = "localhost"
	}

	serverCfg := &tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		MinVersion:   tls.VersionTLS13,
	}
	clientCfg := &tls.Config{
		Certificates: []tls.Certificate{clientCert},
		RootCAs:      pool,
		ServerName:   serverName,
		MinVersion:   tls.VersionTLS13,
	}

	return &grpcTLSConfig{
		serverOption: grpc.Creds(credentials.NewTLS(serverCfg)),
		dialOption:   grpc.WithTransportCredentials(credentials.NewTLS(clientCfg)),
	}, nil
}

// dialOptionOrInsecure 返回客户端拨号选项；未启用 mTLS 时退化为明文（仅限非生产）。
func (c *grpcTLSConfig) dialOptionOrInsecure() grpc.DialOption {
	if c == nil {
		return grpc.WithTransportCredentials(insecure.NewCredentials())
	}
	return c.dialOption
}
