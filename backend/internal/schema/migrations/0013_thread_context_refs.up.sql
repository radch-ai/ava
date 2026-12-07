-- Mid-loop compaction's durable carryover: the ordered reference table
-- a rotation's retained tail stores as.
--   - thread_context_refs carries the explicitly retained segment of
--     one rotation: one row per original thread_messages row, in
--     native order. Sources are never moved or copied — position is
--     the successor's own ordering, unique per thread.
CREATE UNIQUE INDEX IF NOT EXISTS idx_thread_messages_agent_row
    ON thread_messages (agent_id, id);

CREATE TABLE thread_context_refs (
  agent_id TEXT NOT NULL REFERENCES agents(id) ON DELETE CASCADE,
  thread_id TEXT NOT NULL,
  position INTEGER NOT NULL CHECK (position >= 0),
  message_id TEXT NOT NULL,
  PRIMARY KEY (thread_id, position),
  UNIQUE (thread_id, message_id),
  FOREIGN KEY (agent_id, thread_id) REFERENCES threads(agent_id, id) ON DELETE CASCADE,
  FOREIGN KEY (agent_id, message_id) REFERENCES thread_messages(agent_id, id) ON DELETE CASCADE
);
CREATE INDEX idx_thread_context_refs_message ON thread_context_refs(agent_id, message_id);
