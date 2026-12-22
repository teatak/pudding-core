CREATE TABLE IF NOT EXISTS output_turns (
 seq INTEGER PRIMARY KEY,
 turn_id TEXT NOT NULL UNIQUE REFERENCES turns(id) ON DELETE CASCADE,
 session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS output_turns_session ON output_turns(session_id,seq);
CREATE TABLE IF NOT EXISTS output_messages (
 turn_id TEXT NOT NULL REFERENCES output_turns(turn_id) ON DELETE CASCADE,
 message_id TEXT NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
 PRIMARY KEY(turn_id,message_id)
);
CREATE INDEX IF NOT EXISTS output_messages_message ON output_messages(message_id);
