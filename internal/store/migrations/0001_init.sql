CREATE TABLE teams (
  id                 uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  name               text NOT NULL UNIQUE,
  monthly_budget_usd numeric(12,4) NOT NULL CHECK (monthly_budget_usd >= 0),  -- 0 = blocked
  rpm_limit          integer NOT NULL CHECK (rpm_limit >= 0),
  tpm_limit          integer NOT NULL CHECK (tpm_limit >= 0),
  created_at         timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE api_keys (
  id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  team_id     uuid NOT NULL REFERENCES teams(id),
  name        text NOT NULL,
  prefix      text NOT NULL,                  -- first 12 chars ("lgw_" + 8), for humans/logs
  key_hash    bytea NOT NULL UNIQUE,          -- sha256(full key)
  created_at  timestamptz NOT NULL DEFAULT now(),
  revoked_at  timestamptz
);

CREATE TABLE usage_events (
  id                bigserial PRIMARY KEY,
  request_id        text NOT NULL,
  team_id           uuid NOT NULL REFERENCES teams(id),
  api_key_id        uuid NOT NULL REFERENCES api_keys(id),
  model_alias       text NOT NULL,
  provider          text NOT NULL,
  provider_model    text NOT NULL,
  prompt_tokens     integer NOT NULL CHECK (prompt_tokens >= 0),
  completion_tokens integer NOT NULL CHECK (completion_tokens >= 0),
  cost_usd          numeric(14,8) NOT NULL CHECK (cost_usd >= 0),
  status_code       integer NOT NULL,
  attempts          integer NOT NULL,
  latency_ms        integer NOT NULL,
  created_at        timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX usage_events_team_month ON usage_events (team_id, created_at);
