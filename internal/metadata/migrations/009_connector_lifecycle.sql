ALTER TABLE mcpguard.connectors
  ADD COLUMN probe_code text,
  ADD COLUMN archived_at timestamptz,
  ADD CONSTRAINT connectors_archived_disabled CHECK (NOT enabled OR archived_at IS NULL);

ALTER TABLE mcpguard.connectors DROP CONSTRAINT connectors_org_id_name_key;
CREATE UNIQUE INDEX connectors_active_name ON mcpguard.connectors (org_id, name) WHERE archived_at IS NULL;

CREATE TABLE mcpguard.connector_group_grants (
  org_id uuid NOT NULL,
  connector_id uuid NOT NULL,
  group_id uuid NOT NULL,
  PRIMARY KEY (org_id, connector_id, group_id),
  FOREIGN KEY (org_id, connector_id) REFERENCES mcpguard.connectors (org_id, id),
  FOREIGN KEY (org_id, group_id) REFERENCES mcpguard.control_groups (org_id, id)
);

CREATE INDEX connector_group_grantee ON mcpguard.connector_group_grants (org_id, group_id, connector_id);

ALTER TABLE mcpguard.connector_audit
  ADD COLUMN detail_code text;

ALTER TABLE mcpguard.connector_audit DROP CONSTRAINT connector_audit_event_type_check;
ALTER TABLE mcpguard.connector_audit ADD CONSTRAINT connector_audit_event_type_check
  CHECK (event_type IN ('CREATED','UPDATED','GRANTS_UPDATED','TEST_PASSED','TEST_FAILED','ENABLED','DISABLED','ARCHIVED'));

REVOKE ALL ON mcpguard.connector_group_grants FROM PUBLIC;

ALTER TABLE mcpguard.control_resources DROP CONSTRAINT IF EXISTS control_resources_name_check;
ALTER TABLE mcpguard.control_resources ADD CONSTRAINT control_resources_name_check
  CHECK (name IN ('demo.pg','demo.redis','demo.directory','demo.inventory','jenkins','kubernetes'));
