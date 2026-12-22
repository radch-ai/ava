-- Mid-loop compaction's durable carryover: the ordered reference table
-- a rotation's retained tail stores as.
--   - thread_context_refs carries the explicitly retained segment of
--     one rotation: one row per original thread_messages row, in
--     native order. Sources are never moved or copied — position is
--     the successor's own ordering, unique per thread.
CREATE UNIQUE INDEX IF NOT EXISTS idx_thread_messages_agent_row
    ON thread_messages (agent_id, id);

-- The task-owner twin: the FK parent for task-owned references.
CREATE UNIQUE INDEX IF NOT EXISTS idx_thread_messages_task_row
    ON thread_messages (task_id, id);

-- Owner columns follow thread_messages: exactly one owner per row,
-- and a reference can only name a row and a thread of that owner.
CREATE TABLE thread_context_refs (
  agent_id TEXT REFERENCES agents(id) ON DELETE CASCADE,
  task_id TEXT REFERENCES subagent_tasks(execution_id) ON DELETE CASCADE,
  thread_id TEXT NOT NULL,
  position INTEGER NOT NULL CHECK (position >= 0),
  message_id TEXT NOT NULL,
  CHECK ((agent_id IS NULL) <> (task_id IS NULL)),
  PRIMARY KEY (thread_id, position),
  UNIQUE (thread_id, message_id),
  FOREIGN KEY (agent_id, thread_id) REFERENCES threads(agent_id, id) ON DELETE CASCADE,
  FOREIGN KEY (task_id, thread_id) REFERENCES threads(task_id, id) ON DELETE CASCADE,
  FOREIGN KEY (agent_id, message_id) REFERENCES thread_messages(agent_id, id) ON DELETE CASCADE,
  FOREIGN KEY (task_id, message_id) REFERENCES thread_messages(task_id, id) ON DELETE CASCADE
);
CREATE INDEX idx_thread_context_refs_message ON thread_context_refs(agent_id, message_id);
CREATE INDEX idx_thread_context_refs_task_message ON thread_context_refs(task_id, message_id);
