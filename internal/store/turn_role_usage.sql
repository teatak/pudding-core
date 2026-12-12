CREATE TABLE IF NOT EXISTS turn_role_usage (
    turn_id                 TEXT NOT NULL REFERENCES turns(id) ON DELETE CASCADE,
    role                    TEXT NOT NULL,
    provider                TEXT NOT NULL,
    model                   TEXT NOT NULL,
    input_uncached_tokens   INTEGER,
    input_cached_tokens     INTEGER,
    cache_creation_tokens   INTEGER,
    output_content_tokens   INTEGER,
    output_reasoning_tokens INTEGER,
    PRIMARY KEY (turn_id, role)
);
