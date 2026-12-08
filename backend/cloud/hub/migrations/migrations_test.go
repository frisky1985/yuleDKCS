package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	_ "github.com/lib/pq"
)

// requiredTables 是 003 引入的计费地基表。
// 缺任一张即说明迁移文件缺失或执行不完整。
var requiredTables = []string{
	"accounts",
	"partners",
	"partner_payout_accounts",
	"plans",
	"price_rules",
	"split_rules",
	"orders",
	"payment_txns",
	"subscriptions",
	"entitlements",
	"activation_codes",
	"usage_records",
	"ledger_entries",
	"split_instructions",
	"settlement_batches",
	"refunds",
}

// TestMigrationsApplyCleanly 在真实 PostgreSQL 上按序执行全部迁移。
//
// 需要 TEST_DATABASE_URL，未设置时跳过（本地默认无数据库）。
// CI 中由 l2-migrations 任务提供 PostgreSQL 16 service。
func TestMigrationsApplyCleanly(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping migration execution test")
	}

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open database: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("ping database: %v", err)
	}

	// 单连接执行，保证 search_path 对所有语句生效
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("acquire conn: %v", err)
	}
	defer conn.Close()

	// 每个测试用独立 schema，避免污染公共库
	schema := fmt.Sprintf("mig_test_%d", time.Now().UnixNano())
	if _, err := conn.ExecContext(ctx, `CREATE SCHEMA "`+schema+`"`); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	defer func() {
		// 先清理 schema，再关闭连接（defer 为后进先出）
		_, _ = conn.ExecContext(context.Background(), `DROP SCHEMA "`+schema+`" CASCADE`)
	}()

	if _, err := conn.ExecContext(ctx, `SET search_path TO "`+schema+`"`); err != nil {
		t.Fatalf("set search_path: %v", err)
	}

	// 迁移运行器会在公共库创建该表；测试库需等价初始化
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    VARCHAR(64) PRIMARY KEY,
		applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	)`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}

	files, err := migrationFiles()
	if err != nil {
		t.Fatalf("list migrations: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("no migration files found")
	}

	// 003 必须在列表中，否则计费地基会被静默跳过
	hasBilling := false
	for _, f := range files {
		if f == "003_billing_core.sql" {
			hasBilling = true
		}
	}
	if !hasBilling {
		t.Fatal("003_billing_core.sql not found in migrations directory")
	}

	applied := map[string]bool{}
	for _, f := range files {
		version := strings.TrimSuffix(f, ".sql")
		if applied[version] {
			t.Fatalf("duplicate migration version: %s", version)
		}
		body, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", version, err)
		}
		if _, err := conn.ExecContext(ctx, string(body)); err != nil {
			t.Fatalf("apply %s failed: %v", f, err)
		}
		applied[version] = true
	}

	// 断言全部计费表存在
	for _, table := range requiredTables {
		var n int
		err := conn.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM information_schema.tables
			 WHERE table_schema = $1 AND table_name = $2`, schema, table).Scan(&n)
		if err != nil {
			t.Fatalf("check table %s: %v", table, err)
		}
		if n != 1 {
			t.Fatalf("table %s not created by migrations", table)
		}
	}

	// 幂等性：迁移文件均使用 IF NOT EXISTS / ON CONFLICT，重复执行不应报错
	for _, f := range files {
		body, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		if _, err := conn.ExecContext(ctx, string(body)); err != nil {
			t.Fatalf("re-apply %s not idempotent: %v", f, err)
		}
	}
}

// migrationFiles 返回按版本号排序的 .sql 文件名。
func migrationFiles() ([]string, error) {
	entries, err := os.ReadDir(".")
	if err != nil {
		return nil, err
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		files = append(files, e.Name())
	}
	sort.Strings(files)
	return files, nil
}
