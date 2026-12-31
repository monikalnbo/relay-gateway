-- relay-gateway DDL 草案（骨架，未在真实库执行）
-- 金额：BIGINT 微元，1 元 = 1,000,000 微元，禁止浮点。

CREATE TABLE customers (
    customer_id   BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name          TEXT NOT NULL,
    password_hash TEXT NOT NULL,               -- Argon2id/bcrypt
    balance_micro BIGINT NOT NULL DEFAULT 100000, -- 初始赠送 0.1 元
    group_id      BIGINT,
    status        TEXT NOT NULL DEFAULT 'active', -- active|frozen|arrears
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE groups (
    group_id            BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name                TEXT NOT NULL,
    price_ratio_permille BIGINT NOT NULL DEFAULT 1000,
    concurrency_max     INT NOT NULL DEFAULT 5,
    arrears_limit_micro BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE tokens (
    token_id      BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    customer_id   BIGINT NOT NULL REFERENCES customers(customer_id),
    prefix        TEXT NOT NULL,
    hash          TEXT NOT NULL,               -- 只存哈希，明文只显示一次
    revoked       BOOLEAN NOT NULL DEFAULT FALSE,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_tokens_prefix ON tokens(prefix);
CREATE TABLE token_groups (
    token_id BIGINT NOT NULL REFERENCES tokens(token_id),
    group_id BIGINT NOT NULL REFERENCES groups(group_id),
    PRIMARY KEY (token_id, group_id)
);

CREATE TABLE channels (
    channel_id       BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    protocol         TEXT NOT NULL,            -- anthropic|openai
    base_url         TEXT NOT NULL,            -- 仅服务端内部，永不返回下游
    encrypted_key    BYTEA NOT NULL,           -- Master Key 加密后的上游密钥
    supports_usage   BOOLEAN NOT NULL DEFAULT FALSE,
    healthy          BOOLEAN NOT NULL DEFAULT TRUE,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE TABLE group_channels (
    group_id   BIGINT NOT NULL REFERENCES groups(group_id),
    channel_id BIGINT NOT NULL REFERENCES channels(channel_id),
    PRIMARY KEY (group_id, channel_id)
);

-- 消费/充值流水：最终账本，不分区，request_id 全局唯一保幂等
CREATE TABLE ledger (
    ledger_id    BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    request_id   TEXT UNIQUE,                  -- 4组4位十六进制；充值/赠送可空
    customer_id  BIGINT NOT NULL REFERENCES customers(customer_id),
    kind         TEXT NOT NULL,                -- gift|recharge|consumption|refund
    amount_micro BIGINT NOT NULL,              -- 正入账，负消费
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX idx_ledger_customer_time ON ledger(customer_id, created_at);

-- 结算幂等键表（与 ledger 二选一或并存，骨架先留）
CREATE TABLE settled_requests (
    request_id TEXT PRIMARY KEY,
    settled_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 调用元数据：只存元数据不存原文，按月分区 + DEFAULT 兜底
CREATE TABLE call_records (
    request_id       TEXT NOT NULL,
    customer_id      BIGINT NOT NULL,
    token_id         BIGINT NOT NULL,
    protocol         TEXT NOT NULL,
    model            TEXT NOT NULL,
    group_id         BIGINT,
    estimated_micro  BIGINT NOT NULL DEFAULT 0,
    actual_micro     BIGINT NOT NULL DEFAULT 0,
    input_tokens     BIGINT NOT NULL DEFAULT 0,
    output_tokens    BIGINT NOT NULL DEFAULT 0,
    client_ip        INET,
    status           TEXT NOT NULL,            -- ok|failed|disconnected|insufficient_balance
    error_code       TEXT,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    finished_at      TIMESTAMPTZ
) PARTITION BY RANGE (created_at);
CREATE TABLE call_records_default PARTITION OF call_records DEFAULT;
-- 启动时/定时任务提前建好下 2 个月分区，例：
-- CREATE TABLE call_records_2026_12 PARTITION OF call_records
--   FOR VALUES FROM ('2026-12-01') TO ('2027-01-01');
CREATE INDEX idx_call_customer_time ON call_records(customer_id, created_at);
