ALTER TABLE sessions ADD COLUMN native_subagent_parent_id TEXT NOT NULL DEFAULT '';

CREATE INDEX sessions_api_codex_thread_idx ON sessions(source_id, native_session_id)
  WHERE agent='codex' AND artifact_role='transcript' AND artifact_id<>'';
CREATE INDEX sessions_api_codex_children_idx ON sessions(source_id, native_subagent_parent_id)
  WHERE agent='codex' AND artifact_role='transcript' AND artifact_id<>'';
