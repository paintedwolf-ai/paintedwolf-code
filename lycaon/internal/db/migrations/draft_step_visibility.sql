ALTER TABLE messages ADD COLUMN search_visible INTEGER GENERATED ALWAYS AS (
    visibility IN ('transcript') AND (kind != 'draft' OR draft_status IN ('committed', 'step'))
) VIRTUAL;
DROP TRIGGER IF EXISTS messages_fts_insert;
CREATE TRIGGER IF NOT EXISTS messages_fts_insert AFTER INSERT ON messages BEGIN
    INSERT INTO messages_fts(rowid, content, kind)
    SELECT new.rowid, new.content, new.kind
    WHERE new.search_visible;
END;
DROP TRIGGER IF EXISTS messages_fts_delete;
CREATE TRIGGER IF NOT EXISTS messages_fts_delete AFTER DELETE ON messages BEGIN
    INSERT INTO messages_fts(messages_fts, rowid, content, kind)
    SELECT 'delete', old.rowid, old.content, old.kind
    WHERE old.search_visible;
END;
DROP TRIGGER IF EXISTS messages_fts_update;
CREATE TRIGGER IF NOT EXISTS messages_fts_update AFTER UPDATE ON messages BEGIN
    INSERT INTO messages_fts(messages_fts, rowid, content, kind)
    SELECT 'delete', old.rowid, old.content, old.kind
    WHERE old.search_visible;
    INSERT INTO messages_fts(rowid, content, kind)
    SELECT new.rowid, new.content, new.kind
    WHERE new.search_visible;
END;
UPDATE messages
SET draft_status = 'step'
WHERE role = 'assistant'
  AND origin = 'model'
  AND visibility = 'transcript'
  AND kind IN ('', 'draft')
  AND draft_status = 'committed'
  AND draft_version_count >= 1
  AND COALESCE(completion_report_json, '') = ''
  AND json_valid(tool_calls_json)
  AND json_type(tool_calls_json) = 'array'
  AND json_array_length(tool_calls_json) > 0
  AND (
      EXISTS (
          SELECT 1
          FROM invocation_receipts r
          WHERE r.session_id = messages.session_id
            AND r.assistant_message_id = messages.id
      )
      OR EXISTS (
          SELECT 1
          FROM messages tr
          WHERE tr.session_id = messages.session_id
            AND tr.role = 'tool'
            AND tr.ord > messages.ord
            AND json_valid(tr.tool_result_json)
            AND (
                json_extract(tr.tool_result_json, '$.assistant_message_id') = messages.id
                OR json_extract(tr.tool_result_json, '$.tool_call_id') IN (
                    SELECT json_extract(tc.value, '$.id')
                    FROM json_each(messages.tool_calls_json) tc
                    WHERE json_extract(tc.value, '$.id') IS NOT NULL
                      AND json_extract(tc.value, '$.id') != ''
                )
            )
      )
  );
