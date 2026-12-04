CREATE TABLE IF NOT EXISTS turn_usage (
    turn_id                 TEXT PRIMARY KEY REFERENCES turns(id) ON DELETE CASCADE,
    input_uncached_tokens   INTEGER NOT NULL,
    input_cached_tokens     INTEGER NOT NULL,
    cache_creation_tokens   INTEGER NOT NULL,
    output_content_tokens   INTEGER NOT NULL,
    output_reasoning_tokens INTEGER NOT NULL
);
