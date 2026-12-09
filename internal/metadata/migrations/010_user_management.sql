CREATE TABLE mcpguard.console_logins (
  org_id uuid NOT NULL,
  principal_id uuid NOT NULL,
  username text NOT NULL UNIQUE CHECK(length(username) BETWEEN 1 AND 64),
  password_hash text NOT NULL CHECK(length(password_hash) BETWEEN 32 AND 256),
  enabled boolean NOT NULL DEFAULT true,
  updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(org_id, principal_id),
  FOREIGN KEY(org_id, principal_id) REFERENCES mcpguard.principals(org_id, id)
);
CREATE INDEX console_logins_enabled_username ON mcpguard.console_logins(username) WHERE enabled;
REVOKE ALL ON TABLE mcpguard.console_logins FROM PUBLIC;
