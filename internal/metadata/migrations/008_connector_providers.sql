ALTER TABLE mcpguard.connectors DROP CONSTRAINT connectors_kind_check;
ALTER TABLE mcpguard.connectors ADD CONSTRAINT connectors_kind_check
  CHECK (kind ~ '^[a-z][a-z0-9_-]{1,31}$');
