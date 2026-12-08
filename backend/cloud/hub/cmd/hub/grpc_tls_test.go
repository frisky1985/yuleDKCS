package main

import (
	"testing"
)

func clearGRPCTLSEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"GRPC_TLS_CERT_FILE",
		"GRPC_TLS_KEY_FILE",
		"GRPC_TLS_CLIENT_CA_FILE",
		"GRPC_TLS_CLIENT_CERT_FILE",
		"GRPC_TLS_CLIENT_KEY_FILE",
		"GRPC_TLS_SERVER_NAME",
	} {
		t.Setenv(k, "")
	}
}

func TestLoadGRPCTLS_Unconfigured(t *testing.T) {
	clearGRPCTLSEnv(t)

	cfg, err := loadGRPCTLS()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg != nil {
		t.Fatal("expected nil config when no mTLS env is set")
	}
}

// 只配置一部分必须报错，不能静默退化为明文。
func TestLoadGRPCTLS_PartialConfigRejected(t *testing.T) {
	clearGRPCTLSEnv(t)
	t.Setenv("GRPC_TLS_CERT_FILE", "/tmp/server.crt")

	if _, err := loadGRPCTLS(); err == nil {
		t.Fatal("expected error for partial mTLS configuration")
	}
}

func TestLoadGRPCTLS_MissingFilesRejected(t *testing.T) {
	clearGRPCTLSEnv(t)
	t.Setenv("GRPC_TLS_CERT_FILE", "/nonexistent/server.crt")
	t.Setenv("GRPC_TLS_KEY_FILE", "/nonexistent/server.key")
	t.Setenv("GRPC_TLS_CLIENT_CA_FILE", "/nonexistent/ca.crt")

	if _, err := loadGRPCTLS(); err == nil {
		t.Fatal("expected error when certificate files are missing")
	}
}

// 客户端证书与私钥必须成对出现。
func TestLoadGRPCTLS_ClientCertWithoutKeyRejected(t *testing.T) {
	clearGRPCTLSEnv(t)
	t.Setenv("GRPC_TLS_CERT_FILE", "/nonexistent/server.crt")
	t.Setenv("GRPC_TLS_KEY_FILE", "/nonexistent/server.key")
	t.Setenv("GRPC_TLS_CLIENT_CA_FILE", "/nonexistent/ca.crt")
	t.Setenv("GRPC_TLS_CLIENT_CERT_FILE", "/nonexistent/client.crt")

	if _, err := loadGRPCTLS(); err == nil {
		t.Fatal("expected error for client cert without key")
	}
}
