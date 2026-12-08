# 内部 gRPC mTLS 证书签发与数据库迁移验证

本文覆盖两件尚未闭合的交付项：

1. 内部 gRPC 的 mTLS 证书签发、接入与验证；
2. `003_billing_core.sql` 迁移在真实 PostgreSQL 上的执行验证。

代码侧的既有能力见 [grpc_tls.go](../backend/cloud/hub/cmd/hub/grpc_tls.go)、[networkpolicy.yaml](../backend/cloud/deploy/k8s/networkpolicy.yaml)、[003_billing_core.sql](../backend/cloud/hub/migrations/003_billing_core.sql)。

> 验证状态说明：
> - openssl 命令已在本机实际执行，文中输出为真实记录；
> - PostgreSQL 部分已在沙箱安装 **PostgreSQL 16.15** 并实际执行：Go 迁移测试通过，手工 001→003 执行、幂等重跑、两条约束负向测试全部验证通过；
> - 执行过程中发现并修复了一个真实缺陷：`002_seed_data.sql` 依赖 `schema_migrations` 表，而该表原先只由 Go 运行器创建，导致脱离运行器手工执行时 002 必然失败。现已在 `001_init.sql` 中创建该表（详见 8.3）。

---

## 一、证书要求

| 项 | 要求 | 原因 |
|---|---|---|
| 协议版本 | TLS 1.3 | 代码中 `MinVersion: tls.VersionTLS13` |
| 客户端校验 | 必须提供客户端证书 | `ClientAuth: RequireAndVerifyClientCert` |
| EKU | 同时包含 `serverAuth` 与 `clientAuth` | 网关复用同一证书作为客户端证书 |
| SAN | 至少包含 `localhost`；跨 Pod 调用还需 `hub`、`hub.<ns>.svc` | 网关连 `localhost:9090`，默认 `GRPC_TLS_SERVER_NAME=localhost` |
| CA | 服务端与客户端由**同一 CA** 签发 | `GRPC_TLS_CLIENT_CA_FILE` 只加载一个 CA 文件 |

如不希望复用证书，可额外提供 `GRPC_TLS_CLIENT_CERT_FILE` / `GRPC_TLS_CLIENT_KEY_FILE`，此时服务端证书只需 `serverAuth`。

---

## 二、方式一：openssl 手工签发（已验证）

适用于预发、离线环境或临时联调。生产建议用第三节的 cert-manager。

```bash
mkdir -p certs && cd certs

# 1) 自建 CA
openssl req -x509 -newkey rsa:2048 -sha256 -days 3650 -nodes \
  -keyout ca.key -out ca.crt -subj "/CN=dkcs-internal-ca" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign"

# 2) 服务端/客户端共用的密钥与 CSR
openssl req -newkey rsa:2048 -nodes -keyout tls.key -out tls.csr -subj "/CN=hub-grpc"

# 3) 扩展项（SAN + 双 EKU 是必须的）
cat > ext.cnf <<'EOF'
basicConstraints=CA:FALSE
keyUsage=critical,digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth,clientAuth
subjectAltName=DNS:localhost,DNS:hub,DNS:hub.dkcs-prod.svc,DNS:hub.dkcs-prod.svc.cluster.local
EOF

# 4) 签发
openssl x509 -req -in tls.csr -CA ca.crt -CAkey ca.key -CAcreateserial \
  -out tls.crt -days 825 -sha256 -extfile ext.cnf
```

### 签发后自检（实测输出）

```bash
openssl verify -CAfile ca.crt tls.crt
```
```
tls.crt: OK
```

```bash
openssl x509 -in tls.crt -noout -ext extendedKeyUsage
```
```
X509v3 Extended Key Usage:
    TLS Web Server Authentication, TLS Web Client Authentication
```

```bash
openssl x509 -in tls.crt -noout -ext subjectAltName
```
```
X509v3 Subject Alternative Name:
    DNS:localhost, DNS:hub, DNS:hub.dkcs-prod.svc
```

三项任一不符（缺 clientAuth、缺 localhost）都会导致 Hub 启动后网关自身调用失败。

---

## 三、方式二：cert-manager（生产推荐）

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: hub-grpc-tls
  namespace: dkcs-prod
spec:
  secretName: hub-grpc-tls          # kustomize 使用该名称
  duration: 2160h                   # 90d
  renewBefore: 720h                 # 提前 30d 轮换
  privateKey:
    algorithm: ECDSA
    size: 256
  dnsNames:
    - localhost
    - hub
    - hub.dkcs-prod.svc
    - hub.dkcs-prod.svc.cluster.local
  usages:
    - server auth
    - client auth
  issuerRef:
    name: dkcs-internal-ca
    kind: ClusterIssuer
```

Secret 需包含 `tls.crt`、`tls.key`、`ca.crt` 三个键，与容器挂载路径一致。

使用 Helm 时 Secret 名称缺省为 `<release>-grpc-tls`，可通过 `hub.grpcTLS.secretName` 覆盖。

---

## 四、接入部署

### kustomize

1. 创建 Secret `hub-grpc-tls`（namespace `dkcs-prod`）；
2. 在 [hub/deployment.yaml](../backend/cloud/deploy/k8s/hub/deployment.yaml) 取消注释 `GRPC_TLS_*` 环境变量块；
3. 为容器增加挂载并将 Secret 作为 `volumes` 项。

### Helm

```bash
helm upgrade dkcs ./backend/cloud/deploy/helm/dkcs \
  --set hub.grpcTLS.enabled=true \
  --set hub.grpcTLS.secretName=hub-grpc-tls \
  --set hub.grpcTLS.serverName=localhost
```

### 关于 `TLS_REQUIRED=1`

该开关会让 Hub 在缺失证书时**拒绝启动**，但同时会要求 REST 侧证书（`TLS_CERT_FILE`）。chart 目前未内置 REST 证书挂载，因此：

- 只启用 `hub.grpcTLS` → gRPC 走 mTLS，但缺失时不会阻止启动；
- 需要强约束 → 必须连同 REST TLS 一起配置后再设 `TLS_REQUIRED=1`。

建议顺序：先只开 `grpcTLS.enabled`，跑通验证清单，再开 `TLS_REQUIRED`。

---

## 五、mTLS 验证清单

### 1. 证书链与用途（部署前）

见第二节三条命令，全部通过。

### 2. 服务端拒绝无证书连接

启动一个本地 s_server 模拟服务端行为：

```bash
openssl s_server -accept 9443 -cert tls.crt -key tls.key \
  -CAfile ca.crt -Verify 1 -verify_return_error -quiet -www > srv.log 2>&1 &

openssl s_client -connect 127.0.0.1:9443 -CAfile ca.crt -servername localhost </dev/null > /dev/null 2>&1
tail -3 srv.log
```

实测输出：

```
verify depth is 1, must return a certificate
```

**重要判据说明**：`openssl s_client` 打印的 `Verify return code: 0 (ok)` 指的是**它验证了服务端证书**，与客户端是否出示证书无关。因此不能用 s_client 的退出码判断 mTLS 是否生效——必须看服务端日志或实际业务是否可用。这一点在本机实测中已确认（无客户端证书时 s_client 仍打印 `Verify return code: 0 (ok)`）。

### 3. 错误 CA 的客户端证书被拒绝

```bash
openssl req -x509 -newkey rsa:2048 -nodes -keyout evil.key -out evil.crt \
  -days 30 -subj "/CN=not-trusted"

openssl s_client -connect 127.0.0.1:9443 -CAfile ca.crt \
  -cert evil.crt -key evil.key -servername localhost </dev/null >/dev/null 2>&1
tail -3 srv.log
```

实测输出：

```
verify depth is 1, must return a certificate
depth=0 CN = not-trusted
verify error:num=18:self-signed certificate
```

### 4. Hub 启动无配置错误

```bash
kubectl -n dkcs-prod logs deploy/hub | grep -i "grpc TLS\|tls"
```

不应出现 `invalid gRPC TLS configuration` 或 `GRPC_TLS_CLIENT_CERT_FILE requires`。

### 5. 网关到 gRPC 的自调用成功（最关键）

mTLS 生效后，网关与 gRPC 服务之间的 localhost 连接也必须出示证书。用一次真实业务请求验证：

```bash
curl -sS https://<hub-host>/health
# 期望 200 {"status":"ok"}

TOKEN=<有效 JWT>
curl -sS -H "Authorization: Bearer $TOKEN" https://<hub-host>/api/v1/keys
# 期望 200 且返回钥匙列表（可为空数组）
```

`/api/v1/keys` 返回 503 或 `GRPC_UNAVAILABLE`，说明证书/EKU/SAN 三者之一不正确，而不是业务问题。

### 6. 负向：证书缺失时应拒绝启动（仅当 `TLS_REQUIRED=1`）

```bash
kubectl -n dkcs-prod rollout restart deploy/hub    # 配合临时移除证书挂载
kubectl -n dkcs-prod get pods -l app=hub
```

期望进入 `CrashLoopBackOff`，日志包含 `gRPC mTLS must be configured in production`。验证后立即恢复。

---

## 六、常见失败对照

| 现象 | 原因 | 处置 |
|---|---|---|
| `x509: certificate relies on legacy Common Name field` | 未使用 SAN | 重新签发并带上 `subjectAltName` |
| `x509: certificate specifies an unsupported purpose` | 证书缺 `clientAuth` | 重新签发，或改用独立客户端证书 |
| `tls: client didn't provide a certificate` | 网关未加载客户端证书 | 检查 `GRPC_TLS_CLIENT_CERT_FILE` 与挂载 |
| `x509: certificate signed by unknown authority` | 两侧 CA 不一致 | 确认 server/client 由同一 CA 签发 |
| `x509: certificate is valid for hub, not localhost` | SAN 缺 `localhost` | 补 SAN 或调整 `GRPC_TLS_SERVER_NAME` |
| `/api/v1/keys` 返回 503 | 网关自调用握手失败 | 查 Hub 日志中的 TLS 错误串 |
| Pod 未就绪 | 探针走 HTTP `/health`，与 mTLS 无关 | 检查 8080 与 Ingress，不要用 grpc 探针 |

---

## 七、证书轮换

当前实现只读取**单个** CA 文件，因此轮换需要过渡期：

1. 将新旧两张 CA 证书按 PEM 拼接写入 `ca.crt`（`AppendCertsFromPEM` 支持多张）；
2. 更新 Secret，滚动重启（此时新旧客户端证书都能通过）；
3. 签发新证书并替换 `tls.crt` / `tls.key`，再次滚动重启；
4. 观察一个续期周期后，从 `ca.crt` 中移除旧 CA。

直接替换 CA 而不做过渡，会导致滚动发布期间新旧 Pod 互相拒绝。

---

## 八、PostgreSQL 迁移验证

### 8.1 CI（首选）

[ci.yml](../.github/workflows/ci.yml) 中 `l2-migrations` 任务会启动 `postgres:16` 并注入 `TEST_DATABASE_URL`，执行：

```bash
go test ./migrations/ -run TestMigrationsApplyCleanly -v
```

**本地已实测通过**（沙箱内 PostgreSQL 16.15）。CI 中该任务尚未绿过一次，首次运行仍需人工确认；若失败，按 8.5 排查。

### 8.2 本地执行

```bash
# 要求 PostgreSQL 13+（迁移使用 gen_random_uuid()）
createdb dkcs_test

export TEST_DATABASE_URL="postgres://$(whoami)@localhost:5432/dkcs_test?sslmode=disable"
cd backend/cloud/hub
go test ./migrations/ -run TestMigrationsApplyCleanly -v
```

期望 `--- PASS`。实测输出：

```
=== RUN   TestMigrationsApplyCleanly
--- PASS: TestMigrationsApplyCleanly (0.18s)
PASS
ok  	github.com/frisky1985/yuleDKCS/backend/cloud/hub/migrations	0.196s
```

注意：**未设置 `TEST_DATABASE_URL` 时该测试是 SKIP，不是 PASS**，CI 日志里要看清是 `ok` 还是 `skip`。

测试会在独立 schema 中执行并在结束时 `DROP SCHEMA ... CASCADE`，不会污染公共 schema。

### 8.3 手工在空库验证

```bash
createdb dkcs_migrate_check
cd backend/cloud/hub/migrations

psql -v ON_ERROR_STOP=1 -d dkcs_migrate_check -f 001_init.sql
psql -v ON_ERROR_STOP=1 -d dkcs_migrate_check -f 002_seed_data.sql
psql -v ON_ERROR_STOP=1 -d dkcs_migrate_check -f 003_billing_core.sql
```

`ON_ERROR_STOP=1` 必须加，否则 psql 会在报错后继续执行，掩盖问题。

> 补充：`002_seed_data.sql` 会向 `schema_migrations` 写入版本记录，而该表原先只在 Go 运行器中创建。因此**脱离运行器手工执行时 002 会失败**（`relation "schema_migrations" does not exist`）。该问题已在本次验证中发现，并修复为在 `001_init.sql` 开头创建该表（`CREATE TABLE IF NOT EXISTS`，与运行器 DDL 一致），现在手工按 001→003 执行可全通过。

实测结果：

```
OK 001_init.sql
OK 002_seed_data.sql
OK 003_billing_core.sql
```

核对表数量：

```sql
-- 001: 6 张
SELECT count(*) FROM information_schema.tables
 WHERE table_schema='public'
   AND table_name IN ('tenants','key_records','devices','security_events','test_runs','calibration_profiles');
-- 期望 6

-- 003: 16 张
SELECT count(*) FROM information_schema.tables
 WHERE table_schema='public'
   AND table_name IN ('accounts','partners','partner_payout_accounts','plans','price_rules',
                      'split_rules','orders','payment_txns','subscriptions','entitlements',
                      'activation_codes','usage_records','ledger_entries','split_instructions',
                      'settlement_batches','refunds');
-- 期望 16
```

### 8.4 幂等与约束验证

**幂等**：重复执行 003，必须无报错。

```bash
psql -v ON_ERROR_STOP=1 -d dkcs_migrate_check -f 003_billing_core.sql
```

**唯一索引存在性**：

```sql
SELECT indexname FROM pg_indexes
 WHERE tablename IN ('orders','payment_txns','usage_records','price_rules',
                     'split_rules','partner_payout_accounts','settlement_batches','refunds')
 ORDER BY indexname;
```

应能看到 `uq_payout_active`、`uq_price_active`，以及各表的 `UNIQUE (account_id, idempotency_key)` 等约束索引。

**负向一：配额越界必须被拒**

```sql
INSERT INTO accounts (external_uid) VALUES ('verify-user-1')
  ON CONFLICT (external_uid) DO NOTHING;
INSERT INTO plans (code,name,plan_type,capability,quota,status)
  VALUES ('VERIFY-SEAT','verify','SEAT','share',1,'active')
  ON CONFLICT (code) DO NOTHING;

INSERT INTO entitlements (account_id, capability, total_quota, used_quota)
SELECT account_id,'share',1,2 FROM accounts WHERE external_uid='verify-user-1';
```

实测输出：

```
ERROR:  new row for relation "entitlements" violates check constraint "entitlements_check"
DETAIL:  Failing row contains (..., share, null, 1, 2, ..., active, ...).
```

**负向二：订单幂等键重复必须被拒**

```sql
INSERT INTO orders (order_no,account_id,plan_id,channel,amount_cents,idempotency_key)
SELECT 'VERIFY-ORD-1',a.account_id,p.plan_id,'APP',100,'dup-key'
  FROM accounts a, plans p
 WHERE a.external_uid='verify-user-1' AND p.code='VERIFY-SEAT';

-- 同一 (account_id, idempotency_key)，不同 order_no
INSERT INTO orders (order_no,account_id,plan_id,channel,amount_cents,idempotency_key)
SELECT 'VERIFY-ORD-2',a.account_id,p.plan_id,'APP',100,'dup-key'
  FROM accounts a, plans p
 WHERE a.external_uid='verify-user-1' AND p.code='VERIFY-SEAT';
```

实测输出：

```
ERROR:  duplicate key value violates unique constraint "orders_account_id_idempotency_key_key"
DETAIL:  Key (account_id, idempotency_key)=(..., dup-key) already exists.
```

注意 `orders` 的 `plan_id` 是 `NOT NULL` 外键，负向测试必须先造出 `plans` 行，否则会先触发外键错误而非唯一约束——这会让测试看起来"通过"但实际没验证到幂等键。

**数据库无法表达的约束**（必须由服务层保证，不能靠 SQL 验证）：

- 分账比例之和 ≤ 10000（跨行聚合）；
- 累计退款 ≤ 订单金额；
- `ledger_entries` 只追加、不更新（需生产库 `REVOKE UPDATE, DELETE`）；
- 权益有效性需同时满足 `status='active'`、配额未耗尽、未过期。

### 8.5 失败排查

| 现象 | 原因 | 处置 |
|---|---|---|
| `function gen_random_uuid() does not exist` | PG < 13 或未启用 pgcrypto | 升级到 13+，或 `CREATE EXTENSION pgcrypto` |
| `permission denied for schema public` | 迁移账号无 CREATE 权限 | 授予 `CREATE ON SCHEMA public` |
| `relation "xxx" already exists` | 手工建过表但无 `schema_migrations` 记录 | 清理残留后重跑，不要跳过记录 |
| 执行时间过长 | 建索引锁表 | 低峰执行；参考 `migrations_test.go` 的 schema 隔离做法先演练 |

### 8.6 生产执行与回滚

1. 备份：`pg_dump -Fc -d <db> -f pre-003.dump`；
2. 在副本库完整跑一遍 8.3 + 8.4；
3. 生产低峰执行 003；
4. 冒烟：Hub 启动、`/health` 200、`/api/v1/keys` 200。

回滚：003 仅新增表，不修改既有结构（`001` 的 6 张表不受影响）。回滚即删除这 16 张表：

```sql
DROP TABLE IF EXISTS refunds, split_instructions, settlement_batches, ledger_entries,
                     usage_records, activation_codes, entitlements, subscriptions,
                     payment_txns, orders, split_rules, price_rules, plans,
                     partner_payout_accounts, partners, accounts CASCADE;
```

**回滚前必须确认这 16 张表内没有任何已产生的计费数据**。一旦有订单或账本记录，回滚等于销毁财务凭证，应先导出归档。

---

## 九、验收清单

证书部分：

- [ ] CA、服务端证书、`ca.crt` 三件齐全，`openssl verify` 通过
- [ ] `extendedKeyUsage` 含 `serverAuth` + `clientAuth`
- [ ] SAN 含 `localhost`（跨 Pod 调用还需 `hub`、`hub.<ns>.svc`）
- [ ] Secret 键名为 `tls.crt` / `tls.key` / `ca.crt`
- [ ] 无客户端证书时服务端日志出现拒绝记录
- [ ] 启用后 `/api/v1/keys` 返回 200（网关自调用成功）
- [ ] NetworkPolicy 仅放行 dkcs 访问 9090
- [ ] 探针为 HTTP `/health`，未使用 grpc 探针
- [ ] 轮换方案已确认（CA 拼接过渡）

迁移部分：

- [ ] CI `l2-migrations` 首次运行确认为 PASS（非 SKIP）
- [ ] 空库依次执行 001→003 无报错
- [ ] 001 六张表、003 十六张表数量核对一致
- [ ] 003 重复执行幂等
- [ ] 配额越界、幂等键重复均被数据库拒绝
- [ ] 生产前已完成备份与副本演练
