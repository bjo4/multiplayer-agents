-- Optional Secret Store reference for an MCP server. The Control Plane
-- decrypts it and attaches the bearer token; the credential never reaches the
-- Agent container. The reference intentionally has no ON DELETE action so a
-- Secret still in use cannot be removed out from under a registered server.
ALTER TABLE mcp_servers ADD COLUMN secret_id uuid REFERENCES secrets(id);
