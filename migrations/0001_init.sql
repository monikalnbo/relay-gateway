-- relay-gateway PostgreSQL DDL（契约唯一事实源，New API 对标通用版）
-- 金额：BIGINT 微元，1 元 = 1,000,000 微元，禁止浮点。
-- 加锁顺序约定：customers -> tokens -> groups -> channels（短事务，事务内不调上游）。

CREATE TABLE IF NOT EXISTS system_options (
    option_key   TEXT PRIMARY KEY,
    option_value TEXT NOT NULL DEFAULT '',
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

INSERT INTO system_options(option_key, option_value) VALUES
    ('site_name', 'Relay Gateway'),
    ('site_notice', ''),
    ('register_enabled', 'true'),
    ('register_require_email', 'true'),
    ('register_require_invite', 'false'),
    ('register_default_group_id', '0'),
    ('register_gift_micro', '100000'),
    ('register_ip_limit_per_hour', '5'),
    ('register_gift_max_per_ip_day', '2'),
    ('aff_enabled', 'true'),
    ('aff_commission_permille', '100')
ON CONFLICT (option_key) DO NOTHING;

CREATE TABLE IF NOT EXISTS groups (
    group_id             BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name                 TEXT NOT NULL UNIQUE,
    description          TEXT NOT NULL DEFAULT '',
    is_public            BOOLEAN NOT NULL DEFAULT TRUE,
    price_ratio_permille BIGINT NOT NULL DEFAULT 1000 CHECK (price_ratio_permille > 0),
    concurrency_max      INT NOT NULL DEFAULT 5 CHECK (concurrency_max > 0),
    arrears_limit_micro  BIGINT NOT NULL DEFAULT 0 CHECK (arrears_limit_micro >= 0),
    default_max_tokens   INT NOT NULL DEFAULT 4096 CHECK (default_max_tokens > 0),
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 分组可用模型与费率（整数微元 / 1,000,000 Tokens）
CREATE TABLE IF NOT EXISTS group_models (
    group_id                 BIGINT NOT NULL REFERENCES groups(group_id) ON DELETE CASCADE,
    model_id                 TEXT NOT NULL,
    input_micro_per_million  BIGINT NOT NULL CHECK (input_micro_per_million >= 0),
    output_micro_per_million BIGINT NOT NULL CHECK (output_micro_per_million >= 0),
    PRIMARY KEY (group_id, model_id)
);

CREATE TABLE IF NOT EXISTS customers (
    customer_id     BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name            TEXT NOT NULL UNIQUE,
    email           TEXT NOT NULL DEFAULT '',
    password_hash   TEXT NOT NULL,                               -- bcrypt，永不明文
    role            TEXT NOT NULL DEFAULT 'customer' CHECK (role IN ('customer', 'admin')),
    balance_micro   BIGINT NOT NULL DEFAULT 0,                   -- 注册赠送金额由系统设置与防刷策略注入
    group_id        BIGINT REFERENCES groups(group_id),          -- 主分组（与 customer_groups.is_primary 同步）
    note            TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'frozen', 'arrears')),
    token_version   INT NOT NULL DEFAULT 1,                      -- C1: 冻结/改密/改分组递增，会话与缓存立即失效
    sync_dirty      BOOLEAN NOT NULL DEFAULT FALSE,              -- A2: PG 成功而 Redis 失败时标记
    aff_code        TEXT UNIQUE,                                 -- 邀请码
    inviter_id      BIGINT REFERENCES customers(customer_id),
    aff_total_micro BIGINT NOT NULL DEFAULT 0,                   -- 累计邀请返利微元
    invited_count   INT NOT NULL DEFAULT 0,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_customers_email_unique ON customers(LOWER(email)) WHERE email <> '';

-- 客户-分组多对多归属关系（客户只能使用与签发自己所属分组的令牌，防越权套用优惠分组）
CREATE TABLE IF NOT EXISTS customer_groups (
    customer_id BIGINT NOT NULL REFERENCES customers(customer_id) ON DELETE CASCADE,
    group_id    BIGINT NOT NULL REFERENCES groups(group_id) ON DELETE CASCADE,
    is_primary  BOOLEAN NOT NULL DEFAULT FALSE,
    assigned_by BIGINT,
    assigned_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (customer_id, group_id)
);
CREATE INDEX IF NOT EXISTS idx_customer_groups_group ON customer_groups(group_id);

CREATE TABLE IF NOT EXISTS tokens (
    token_id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    customer_id         BIGINT NOT NULL REFERENCES customers(customer_id),
    name                TEXT NOT NULL DEFAULT '',
    prefix              TEXT NOT NULL UNIQUE,                  -- 索引定位，不含敏感明文
    hash                TEXT NOT NULL,                         -- SHA-256 哈希，明文只在创建时显示一次
    enabled             BOOLEAN NOT NULL DEFAULT TRUE,
    concurrency_max     INT NOT NULL DEFAULT 0 CHECK (concurrency_max >= 0),       -- 0=继承分组
    arrears_limit_micro BIGINT NOT NULL DEFAULT -1 CHECK (arrears_limit_micro >= -1), -- -1=继承分组
    quota_limit_micro   BIGINT NOT NULL DEFAULT -1 CHECK (quota_limit_micro >= -1),   -- -1=不限独立额度
    used_micro          BIGINT NOT NULL DEFAULT 0 CHECK (used_micro >= 0),
    expired_at          TIMESTAMPTZ,
    models_json         JSONB NOT NULL DEFAULT '[]'::jsonb,
    allow_ips_json      JSONB NOT NULL DEFAULT '[]'::jsonb,
    revoked             BOOLEAN NOT NULL DEFAULT FALSE,
    revoked_at          TIMESTAMPTZ,
    last_used_at        TIMESTAMPTZ,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_tokens_customer ON tokens(customer_id);
CREATE INDEX IF NOT EXISTS idx_tokens_prefix ON tokens(prefix);

CREATE TABLE IF NOT EXISTS token_groups (
    token_id BIGINT NOT NULL REFERENCES tokens(token_id) ON DELETE CASCADE,
    group_id BIGINT NOT NULL REFERENCES groups(group_id) ON DELETE CASCADE,
    PRIMARY KEY (token_id, group_id)
);

CREATE TABLE IF NOT EXISTS channels (
    channel_id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name                 TEXT NOT NULL UNIQUE,
    protocol             TEXT NOT NULL CHECK (protocol IN ('anthropic', 'openai', 'gemini')),
    base_url             TEXT NOT NULL,                        -- 仅服务端内部，永不返回下游
    encrypted_key        BYTEA NOT NULL,                       -- AEAD 密文（带 version 前缀）
    key_version          INT NOT NULL DEFAULT 1 CHECK (key_version > 0), -- C2: 轮换双解版本
    supports_usage       BOOLEAN NOT NULL DEFAULT FALSE,
    healthy              BOOLEAN NOT NULL DEFAULT TRUE,
    priority             INT NOT NULL DEFAULT 100,
    weight               INT NOT NULL DEFAULT 10 CHECK (weight > 0),
    model_mapping        JSONB NOT NULL DEFAULT '{}'::jsonb,   -- 下游模型名 -> 上游真实模型名
    consecutive_failures INT NOT NULL DEFAULT 0,
    cooldown_until       TIMESTAMPTZ,
    created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS channel_models (
    channel_id BIGINT NOT NULL REFERENCES channels(channel_id) ON DELETE CASCADE,
    model_id   TEXT NOT NULL,
    PRIMARY KEY (channel_id, model_id)
);

CREATE TABLE IF NOT EXISTS group_channels (
    group_id   BIGINT NOT NULL REFERENCES groups(group_id) ON DELETE CASCADE,
    channel_id BIGINT NOT NULL REFERENCES channels(channel_id) ON DELETE CASCADE,
    PRIMARY KEY (group_id, channel_id)
);

-- 消费/充值/兑换码/返利流水：最终账本，不分区，request_id 全局唯一保幂等
CREATE TABLE IF NOT EXISTS ledger (
    ledger_id           BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    request_id          TEXT UNIQUE,                           -- 4组4位十六进制；充值/赠送可空
    customer_id         BIGINT NOT NULL REFERENCES customers(customer_id),
    kind                TEXT NOT NULL CHECK (kind IN ('gift', 'recharge', 'redemption', 'aff_reward', 'consumption', 'refund')),
    amount_micro        BIGINT NOT NULL,                       -- 正入账，负消费
    balance_after_micro BIGINT NOT NULL,
    is_estimated        BOOLEAN NOT NULL DEFAULT FALSE,        -- A4: 断连兜底估算标记
    note                TEXT NOT NULL DEFAULT '',
    operator_id         BIGINT,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_ledger_customer_time ON ledger(customer_id, created_at DESC);

-- 卡密兑换码表
CREATE TABLE IF NOT EXISTS redemption_codes (
    code_id      BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name         TEXT NOT NULL DEFAULT '',
    code         TEXT NOT NULL UNIQUE,
    amount_micro BIGINT NOT NULL CHECK (amount_micro > 0),
    status       TEXT NOT NULL DEFAULT 'unused' CHECK (status IN ('unused', 'used', 'disabled')),
    created_by   BIGINT NOT NULL,
    used_by      BIGINT REFERENCES customers(customer_id),
    used_at      TIMESTAMPTZ,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_redemption_status ON redemption_codes(status, created_at DESC);

-- 结算幂等键表（与 ledger 同事务写入，双保险）
CREATE TABLE IF NOT EXISTS settled_requests (
    request_id   TEXT PRIMARY KEY,
    customer_id  BIGINT NOT NULL REFERENCES customers(customer_id),
    cost_micro   BIGINT NOT NULL CHECK (cost_micro >= 0),
    is_estimated BOOLEAN NOT NULL DEFAULT FALSE,
    settled_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- B1: OpenAI Responses previous_response_id 归属路由映射
CREATE TABLE IF NOT EXISTS response_routes (
    response_id TEXT PRIMARY KEY,
    customer_id BIGINT NOT NULL REFERENCES customers(customer_id),
    group_id    BIGINT NOT NULL REFERENCES groups(group_id),
    channel_id  BIGINT NOT NULL REFERENCES channels(channel_id),
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_response_routes_owner ON response_routes(customer_id, group_id);

-- 调用元数据：只存元数据不存原文，按月分区 + DEFAULT 兜底
CREATE TABLE IF NOT EXISTS call_records (
    request_id       TEXT NOT NULL,
    customer_id      BIGINT NOT NULL,
    token_id         BIGINT NOT NULL,
    protocol         TEXT NOT NULL CHECK (protocol IN ('anthropic_messages', 'openai_chat', 'openai_responses', 'openai_embeddings', 'gemini_generate')),
    model            TEXT NOT NULL,
    group_id         BIGINT,
    channel_id       BIGINT,
    estimated_micro  BIGINT NOT NULL DEFAULT 0,
    actual_micro     BIGINT NOT NULL DEFAULT 0,
    input_tokens     BIGINT NOT NULL DEFAULT 0,
    output_tokens    BIGINT NOT NULL DEFAULT 0,
    is_estimated     BOOLEAN NOT NULL DEFAULT FALSE,
    client_ip        INET,
    status           TEXT NOT NULL CHECK (status IN ('ok', 'failed', 'disconnected', 'insufficient_balance', 'busy', 'invalid_request')),
    error_code       TEXT,
    first_byte_ms    INT,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at      TIMESTAMPTZ
) PARTITION BY RANGE (created_at);
CREATE TABLE IF NOT EXISTS call_records_default PARTITION OF call_records DEFAULT;
CREATE INDEX IF NOT EXISTS idx_call_customer_time ON call_records(customer_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_call_group_time ON call_records(group_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_call_channel_time ON call_records(channel_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_call_token_time ON call_records(token_id, created_at DESC);
CREATE INDEX IF NOT EXISTS idx_call_request_id ON call_records(request_id);

-- 管理与安全审计日志
CREATE TABLE IF NOT EXISTS audit_logs (
    audit_id    BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    actor_id    BIGINT,
    actor_role  TEXT NOT NULL,
    action      TEXT NOT NULL,
    target_type TEXT NOT NULL DEFAULT '',
    target_id   TEXT NOT NULL DEFAULT '',
    detail_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    client_ip   INET,
    request_id  TEXT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_audit_time ON audit_logs(created_at DESC);
