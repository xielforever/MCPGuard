CREATE TABLE IF NOT EXISTS mcpguard.notification_channels (
  org_id uuid NOT NULL REFERENCES mcpguard.organizations(id),
  id uuid NOT NULL,
  name text NOT NULL CHECK (char_length(name) BETWEEN 1 AND 100),
  kind text NOT NULL CHECK (kind IN ('feishu','wecom','dingtalk','telegram','webhook')),
  enabled boolean NOT NULL DEFAULT true,
  config_ciphertext bytea NOT NULL,
  last_test_status text NOT NULL DEFAULT 'NOT_TESTED' CHECK (last_test_status IN ('NOT_TESTED','PASSED','FAILED')),
  last_test_error text NOT NULL DEFAULT '',
  last_tested_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (org_id, id),
  UNIQUE (org_id, name)
);

ALTER TABLE mcpguard.notification_outbox
  ADD COLUMN IF NOT EXISTS last_error text NOT NULL DEFAULT '';
