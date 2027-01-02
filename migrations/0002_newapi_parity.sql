-- 增量安全迁移脚本：可将 v1.x 存量 PostgreSQL 账本无损升级至 v2.0（New API 对标通用版）
-- 幂等可重复执行。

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

ALTER TABLE groups ADD COLUMN IF NOT EXISTS is_public BOOLEAN NOT NULL DEFAULT TRUE;

ALTER TABLE customers ADD COLUMN IF NOT EXISTS email TEXT NOT NULL DEFAULT '';
ALTER TABLE customers ADD COLUMN IF NOT EXISTS aff_code TEXT;
ALTER TABLE customers ADD COLUMN IF NOT EXISTS inviter_id BIGINT REFERENCES customers(customer_id);
ALTER TABLE customers ADD COLUMN IF NOT EXISTS aff_total_micro BIGINT NOT NULL DEFAULT 0;
ALTER TABLE customers ADD COLUMN IF NOT EXISTS invited_count INT NOT NULL DEFAULT 0;
CREATE UNIQUE INDEX IF NOT EXISTS idx_customers_email_unique ON customers(LOWER(email)) WHERE email <> '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_customers_aff_code_unique ON customers(aff_code) WHERE aff_code IS NOT NULL AND aff_code <> '';

ALTER TABLE tokens ADD COLUMN IF NOT EXISTS enabled BOOLEAN NOT NULL DEFAULT TRUE;
ALTER TABLE tokens ADD COLUMN IF NOT EXISTS quota_limit_micro BIGINT NOT NULL DEFAULT -1;
ALTER TABLE tokens ADD COLUMN IF NOT EXISTS used_micro BIGINT NOT NULL DEFAULT 0;
ALTER TABLE tokens ADD COLUMN IF NOT EXISTS expired_at TIMESTAMPTZ;
ALTER TABLE tokens ADD COLUMN IF NOT EXISTS models_json JSONB NOT NULL DEFAULT '[]'::jsonb;
ALTER TABLE tokens ADD COLUMN IF NOT EXISTS allow_ips_json JSONB NOT NULL DEFAULT '[]'::jsonb;

ALTER TABLE channels ADD COLUMN IF NOT EXISTS weight INT NOT NULL DEFAULT 10;
ALTER TABLE channels ADD COLUMN IF NOT EXISTS model_mapping JSONB NOT NULL DEFAULT '{}'::jsonb;
ALTER TABLE channels DROP CONSTRAINT IF EXISTS channels_protocol_check;
ALTER TABLE channels ADD CONSTRAINT channels_protocol_check CHECK (protocol IN ('anthropic', 'openai', 'gemini'));

ALTER TABLE ledger DROP CONSTRAINT IF EXISTS ledger_kind_check;
ALTER TABLE ledger ADD CONSTRAINT ledger_kind_check CHECK (kind IN ('gift', 'recharge', 'redemption', 'aff_reward', 'consumption', 'refund'));

ALTER TABLE call_records DROP CONSTRAINT IF EXISTS call_records_protocol_check;
ALTER TABLE call_records ADD CONSTRAINT call_records_protocol_check CHECK (protocol IN ('anthropic_messages', 'openai_chat', 'openai_responses', 'openai_embeddings', 'gemini_generate'));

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
