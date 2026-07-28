-- stdio MCP servers execute a command inside a container on the runner host,
-- so registration needs the image that command runs in. HTTP transports leave
-- this empty.
ALTER TABLE mcp_servers ADD COLUMN image text NOT NULL DEFAULT '';
