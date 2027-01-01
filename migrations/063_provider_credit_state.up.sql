-- One row per provider key, so every worker and instance agrees on whether an
-- account that ran out of credits may be asked again. The key itself is never
-- stored, only the start of its SHA-256.
CREATE TABLE provider_credit_state (
    provider            TEXT NOT NULL CHECK (provider IN ('openai', 'openrouter')),
    key_fingerprint     TEXT NOT NULL,
    state               TEXT NOT NULL DEFAULT 'active' CHECK (state IN ('active', 'paused', 'recovering')),
    -- version changes with every write and decides who wins a compare-and-swap.
    version             BIGINT NOT NULL DEFAULT 0,
    -- epoch changes only with state, so a late answer can tell it is late.
    epoch               BIGINT NOT NULL DEFAULT 0,
    cooldown_step       SMALLINT NOT NULL DEFAULT 0 CHECK (cooldown_step >= 0),
    refusals            SMALLINT NOT NULL DEFAULT 0 CHECK (refusals >= 0),
    paused_at           TIMESTAMPTZ,
    next_test_at        TIMESTAMPTZ,
    lease_expires_at    TIMESTAMPTZ,
    recovered_at        TIMESTAMPTZ,
    key_checked_at      TIMESTAMPTZ,
    key_limit           DOUBLE PRECISION,
    key_limit_remaining DOUBLE PRECISION,
    PRIMARY KEY (provider, key_fingerprint),
    CHECK (state <> 'paused' OR next_test_at IS NOT NULL),
    CHECK (state <> 'recovering' OR lease_expires_at IS NOT NULL)
);
