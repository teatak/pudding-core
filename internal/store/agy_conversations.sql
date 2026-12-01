CREATE TABLE IF NOT EXISTS agy_conversations (
    agent_session_id TEXT PRIMARY KEY NOT NULL,
    session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    cleanup_after INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_agy_conversations_owner ON agy_conversations(session_id,cleanup_after);
