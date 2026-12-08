-- yuleDKCS Schema v003 — 开放平台计费地基（账户 / 伙伴 / 权益 / 订单 / 账本 / 分账）
--
-- 设计前提（已拍板）：
--   1. 平台统一持牌分账：本库只记录"应付与已下发指令"，不持有资金、不设伙伴余额账户。
--   2. iOS 站外开通：无应用内支付；开通凭 activation_codes 兑换，订单金额可为 0。
--   3. 收费点全保留：ACTIVATION / SUBSCRIPTION / PACK / SEAT 四类商品。
--   4. 多级分账：split_rules 按 (plan, partner, level) 版本化，平台保留剩余比例。
--
-- 通用约定：
--   - 金额一律 BIGINT 分（cents），禁止浮点。
--   - 所有外部回调/重试均以 idempotency_key 或 provider 流水号做唯一约束。
--   - 账本 append-only：ledger_entries 只插入，不更新不删除。
--   - 时间一律 TIMESTAMPTZ。
-- ─────────────────────────────────────────────────────────

-- ── 1. 账户（C 端付费主体） ──
CREATE TABLE IF NOT EXISTS accounts (
    account_id    UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    external_uid  VARCHAR(128) NOT NULL,              -- 与 key_records.owner_id 对应
    tenant_id     UUID REFERENCES tenants(tenant_id),
    status        VARCHAR(16) NOT NULL DEFAULT 'active'
                  CHECK (status IN ('active', 'suspended', 'closed')),
    country       CHAR(2) NOT NULL DEFAULT 'CN',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (external_uid)
);

-- ── 2. 伙伴（B 端主体，支持父子多级） ──
CREATE TABLE IF NOT EXISTS partners (
    partner_id        UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id         UUID REFERENCES tenants(tenant_id),
    parent_partner_id UUID REFERENCES partners(partner_id),
    code              VARCHAR(64) NOT NULL UNIQUE,
    name              VARCHAR(255) NOT NULL,
    kind              VARCHAR(16) NOT NULL
                      CHECK (kind IN ('OEM', 'DEALER', 'TSP', 'INFRA')),
    level             SMALLINT NOT NULL DEFAULT 1 CHECK (level BETWEEN 1 AND 5),
    status            VARCHAR(16) NOT NULL DEFAULT 'pending'
                      CHECK (status IN ('pending', 'active', 'suspended', 'terminated')),
    settlement_cycle  VARCHAR(16) NOT NULL DEFAULT 'T1'
                      CHECK (settlement_cycle IN ('T1', 'T7', 'MONTHLY')),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (parent_partner_id IS NULL OR parent_partner_id <> partner_id)
);

-- ── 3. 分账接收方（持牌机构侧标识，密文存储） ──
CREATE TABLE IF NOT EXISTS partner_payout_accounts (
    payout_account_id     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    partner_id            UUID NOT NULL REFERENCES partners(partner_id) ON DELETE RESTRICT,
    provider              VARCHAR(16) NOT NULL CHECK (provider IN ('WECHAT', 'ALIPAY')),
    receiver_type         VARCHAR(32) NOT NULL,       -- 持牌机构定义的分账接收方类型
    receiver_account_enc  BYTEA NOT NULL,             -- 加密后存储，禁止明文
    receiver_name_masked  VARCHAR(128),
    status                VARCHAR(16) NOT NULL DEFAULT 'active'
                          CHECK (status IN ('active', 'disabled')),
    created_at            TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS uq_payout_active
    ON partner_payout_accounts (partner_id, provider, receiver_type)
    WHERE status = 'active';

-- ── 4. 商品 ──
CREATE TABLE IF NOT EXISTS plans (
    plan_id       UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    code          VARCHAR(64) NOT NULL UNIQUE,
    name          VARCHAR(255) NOT NULL,
    plan_type     VARCHAR(16) NOT NULL
                  CHECK (plan_type IN ('ACTIVATION', 'SUBSCRIPTION', 'PACK', 'SEAT')),
    capability    VARCHAR(48) NOT NULL,               -- 与 entitlement.capability 同一枚举
    duration_days INT,
    quota         INT,
    status        VARCHAR(16) NOT NULL DEFAULT 'draft'
                  CHECK (status IN ('draft', 'active', 'retired')),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (duration_days IS NULL OR duration_days > 0),
    CHECK (quota IS NULL OR quota > 0)
);

-- ── 5. 价格（版本化，历史订单引用旧版本） ──
CREATE TABLE IF NOT EXISTS price_rules (
    price_rule_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    plan_id       UUID NOT NULL REFERENCES plans(plan_id),
    version       INT NOT NULL,
    currency      CHAR(3) NOT NULL DEFAULT 'CNY',
    amount_cents  BIGINT NOT NULL CHECK (amount_cents >= 0),
    effective_from TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    effective_to   TIMESTAMPTZ,
    status        VARCHAR(16) NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'retired')),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (plan_id, version),
    CHECK (effective_to IS NULL OR effective_to > effective_from)
);

-- 同一商品同时只能有一个生效价格，避免并发定价歧义
CREATE UNIQUE INDEX IF NOT EXISTS uq_price_active
    ON price_rules (plan_id) WHERE status = 'active';

-- ── 6. 分账规则（多级，按版本生效） ──
CREATE TABLE IF NOT EXISTS split_rules (
    split_rule_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    plan_id       UUID NOT NULL REFERENCES plans(plan_id),
    partner_id    UUID NOT NULL REFERENCES partners(partner_id),
    level         SMALLINT NOT NULL CHECK (level BETWEEN 1 AND 5),
    ratio_bp      INT NOT NULL CHECK (ratio_bp BETWEEN 0 AND 10000),  -- 万分比
    priority      INT NOT NULL DEFAULT 100,
    version       INT NOT NULL DEFAULT 1,
    effective_from TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    effective_to   TIMESTAMPTZ,
    status        VARCHAR(16) NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'retired')),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (plan_id, partner_id, level, version),
    CHECK (effective_to IS NULL OR effective_to > effective_from)
);
-- 约束"同一商品各生效规则 ratio_bp 之和 <= 10000"由服务层在写规则时校验，
-- 并由日对账任务复核；数据库层不做跨行聚合约束。

-- ── 7. 订单 ──
CREATE TABLE IF NOT EXISTS orders (
    order_id       UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    order_no       VARCHAR(40) NOT NULL UNIQUE,
    account_id     UUID NOT NULL REFERENCES accounts(account_id),
    plan_id        UUID NOT NULL REFERENCES plans(plan_id),
    price_rule_id  UUID REFERENCES price_rules(price_rule_id),
    partner_id     UUID REFERENCES partners(partner_id),   -- 归属渠道，空=平台直销
    channel        VARCHAR(16) NOT NULL
                   CHECK (channel IN ('APP', 'WEB', 'OFFLINE_CODE', 'DEALER')),
    amount_cents   BIGINT NOT NULL CHECK (amount_cents >= 0),
    currency       CHAR(3) NOT NULL DEFAULT 'CNY',
    status         VARCHAR(16) NOT NULL DEFAULT 'pending'
                   CHECK (status IN ('pending', 'paid', 'fulfilled', 'cancelled', 'refunded', 'failed')),
    idempotency_key VARCHAR(128) NOT NULL,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    paid_at        TIMESTAMPTZ,
    fulfilled_at   TIMESTAMPTZ,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (account_id, idempotency_key)
);

CREATE INDEX IF NOT EXISTS idx_orders_account  ON orders (account_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_orders_status   ON orders (status);

-- ── 8. 支付流水（持牌机构回调，幂等） ──
CREATE TABLE IF NOT EXISTS payment_txns (
    payment_txn_id  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    order_id        UUID NOT NULL REFERENCES orders(order_id),
    provider        VARCHAR(16) NOT NULL CHECK (provider IN ('WECHAT', 'ALIPAY')),
    provider_txn_id VARCHAR(128) NOT NULL,
    amount_cents    BIGINT NOT NULL CHECK (amount_cents > 0),
    status          VARCHAR(16) NOT NULL
                    CHECK (status IN ('pending', 'success', 'failed', 'closed', 'refunded')),
    raw_callback    JSONB,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (provider, provider_txn_id)                 -- 回调重复投递不产生第二笔
);

-- ── 9. 订阅实例 ──
CREATE TABLE IF NOT EXISTS subscriptions (
    subscription_id     UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id          UUID NOT NULL REFERENCES accounts(account_id),
    plan_id             UUID NOT NULL REFERENCES plans(plan_id),
    source_order_id     UUID REFERENCES orders(order_id),
    status              VARCHAR(16) NOT NULL
                        CHECK (status IN ('active', 'grace', 'expired', 'cancelled')),
    current_period_start TIMESTAMPTZ NOT NULL,
    current_period_end   TIMESTAMPTZ NOT NULL,
    auto_renew          BOOLEAN NOT NULL DEFAULT FALSE, -- 站外开通通常无自动续费
    created_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at          TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (current_period_end > current_period_start)
);

CREATE INDEX IF NOT EXISTS idx_subs_account ON subscriptions (account_id, status);

-- ── 10. 权益（唯一被绑钥/车控调用的判定源） ──
CREATE TABLE IF NOT EXISTS entitlements (
    entitlement_id  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id      UUID NOT NULL REFERENCES accounts(account_id),
    capability      VARCHAR(48) NOT NULL,
    source_order_id UUID REFERENCES orders(order_id),
    total_quota     INT,                               -- NULL = 不限量
    used_quota      INT NOT NULL DEFAULT 0,
    valid_from      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    valid_to        TIMESTAMPTZ,                       -- NULL = 长期有效
    status          VARCHAR(16) NOT NULL DEFAULT 'active'
                    CHECK (status IN ('active', 'suspended', 'revoked', 'expired')),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CHECK (total_quota IS NULL OR (used_quota >= 0 AND used_quota <= total_quota)),
    CHECK (valid_to IS NULL OR valid_to > valid_from)
);

CREATE INDEX IF NOT EXISTS idx_ent_account_cap
    ON entitlements (account_id, capability, status);

-- ── 11. 激活码（iOS 站外开通入口，明文不落库） ──
CREATE TABLE IF NOT EXISTS activation_codes (
    code_id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    code_hash        BYTEA NOT NULL UNIQUE,            -- SHA-256(带盐)，禁止存明文
    plan_id          UUID NOT NULL REFERENCES plans(plan_id),
    partner_id       UUID REFERENCES partners(partner_id),
    batch_no         VARCHAR(64),
    max_uses         INT NOT NULL DEFAULT 1 CHECK (max_uses BETWEEN 1 AND 1000),
    used_count       INT NOT NULL DEFAULT 0 CHECK (used_count >= 0),
    bound_account_id UUID REFERENCES accounts(account_id),
    status           VARCHAR(16) NOT NULL DEFAULT 'issued'
                     CHECK (status IN ('issued', 'redeemed', 'revoked', 'expired')),
    expires_at       TIMESTAMPTZ,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    redeemed_at      TIMESTAMPTZ,
    CHECK (used_count <= max_uses),
    CHECK (status <> 'redeemed' OR bound_account_id IS NOT NULL)
);

CREATE INDEX IF NOT EXISTS idx_act_code_batch ON activation_codes (batch_no);
CREATE INDEX IF NOT EXISTS idx_act_code_expiry ON activation_codes (status, expires_at);

-- ── 12. 计量（按次/按席位消耗，异步生成） ──
CREATE TABLE IF NOT EXISTS usage_records (
    usage_id       UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    account_id     UUID NOT NULL REFERENCES accounts(account_id),
    entitlement_id UUID REFERENCES entitlements(entitlement_id),
    capability     VARCHAR(48) NOT NULL,
    quantity       INT NOT NULL DEFAULT 1 CHECK (quantity > 0),
    ref_type       VARCHAR(32),
    ref_id         VARCHAR(128),
    idempotency_key VARCHAR(128) NOT NULL,
    occurred_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (account_id, idempotency_key)
);

CREATE INDEX IF NOT EXISTS idx_usage_account ON usage_records (account_id, occurred_at);

-- ── 13. 账本（append-only 双分录，只记录权利义务，不记录资金余额） ──
CREATE TABLE IF NOT EXISTS ledger_entries (
    entry_id     BIGSERIAL PRIMARY KEY,
    txn_group    UUID NOT NULL,                        -- 同一业务事件的借贷同组
    account_type VARCHAR(16) NOT NULL
                 CHECK (account_type IN ('PLATFORM', 'PARTNER', 'CUSTOMER')),
    account_ref  VARCHAR(128) NOT NULL,                -- partner_id / account_id / 'PLATFORM'
    direction    CHAR(1) NOT NULL CHECK (direction IN ('D', 'C')),
    amount_cents BIGINT NOT NULL CHECK (amount_cents > 0),
    currency     CHAR(3) NOT NULL DEFAULT 'CNY',
    biz_type     VARCHAR(24) NOT NULL,                 -- PAYMENT / REFUND / SPLIT / FEE
    ref_type     VARCHAR(32),
    ref_id       VARCHAR(128),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_ledger_group ON ledger_entries (txn_group);
CREATE INDEX IF NOT EXISTS idx_ledger_ref   ON ledger_entries (ref_type, ref_id);
CREATE INDEX IF NOT EXISTS idx_ledger_acct  ON ledger_entries (account_type, account_ref);

-- ── 14. 分账指令（下发给持牌机构；负数为退款冲正） ──
CREATE TABLE IF NOT EXISTS split_instructions (
    instruction_id  UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    order_id        UUID NOT NULL REFERENCES orders(order_id),
    partner_id      UUID NOT NULL REFERENCES partners(partner_id),
    payout_account_id UUID REFERENCES partner_payout_accounts(payout_account_id),
    level           SMALLINT NOT NULL CHECK (level BETWEEN 1 AND 5),
    amount_cents    BIGINT NOT NULL CHECK (amount_cents <> 0),
    currency        CHAR(3) NOT NULL DEFAULT 'CNY',
    status          VARCHAR(16) NOT NULL
                    CHECK (status IN ('pending', 'submitted', 'succeeded', 'failed', 'reversed')),
    provider_req_no VARCHAR(64) NOT NULL UNIQUE,       -- 我方请求幂等号
    provider_txn_id VARCHAR(128),
    description     VARCHAR(255),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_split_order   ON split_instructions (order_id);
CREATE INDEX IF NOT EXISTS idx_split_partner ON split_instructions (partner_id, status);

-- ── 15. 结算批次 ──
CREATE TABLE IF NOT EXISTS settlement_batches (
    settlement_id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    partner_id    UUID NOT NULL REFERENCES partners(partner_id),
    cycle         VARCHAR(16) NOT NULL,
    period_start  TIMESTAMPTZ NOT NULL,
    period_end    TIMESTAMPTZ NOT NULL,
    gross_cents   BIGINT NOT NULL DEFAULT 0,
    refund_cents  BIGINT NOT NULL DEFAULT 0,
    fee_cents     BIGINT NOT NULL DEFAULT 0,
    net_cents     BIGINT NOT NULL DEFAULT 0,
    status        VARCHAR(16) NOT NULL DEFAULT 'open'
                  CHECK (status IN ('open', 'locked', 'submitted', 'settled', 'failed')),
    locked_at     TIMESTAMPTZ,
    settled_at    TIMESTAMPTZ,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (partner_id, cycle, period_start, period_end),
    CHECK (period_end > period_start)
);

-- ── 16. 退款（必须反向冲正原分账） ──
CREATE TABLE IF NOT EXISTS refunds (
    refund_id       UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    order_id        UUID NOT NULL REFERENCES orders(order_id),
    account_id      UUID NOT NULL REFERENCES accounts(account_id),
    amount_cents    BIGINT NOT NULL CHECK (amount_cents > 0),
    reason          VARCHAR(64),
    status          VARCHAR(16) NOT NULL
                    CHECK (status IN ('requested', 'approved', 'succeeded', 'failed')),
    idempotency_key VARCHAR(128) NOT NULL,
    provider_refund_id VARCHAR(128),
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (order_id, idempotency_key)
);

-- "累计退款 <= 订单金额"由服务层在事务内校验（需 SUM 聚合，不适合单表 CHECK）。
