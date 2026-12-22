ALTER TABLE api_tokens ADD COLUMN mcp_calls_per_minute INTEGER NOT NULL DEFAULT 0;

-- SQLite 可能复用被吊销的行 ID；限流用签发时的哈希，OAuth 刷新不改它。
ALTER TABLE api_tokens ADD COLUMN mcp_rate_key TEXT NOT NULL DEFAULT '';
UPDATE api_tokens SET mcp_rate_key = token_hash;
