, amounts AS (
 SELECT root_id,
 SUM(estimated_nano_usd) AS nano_usd, SUM(prompt_tokens + completion_tokens) AS tokens,
 COUNT(DISTINCT CASE WHEN caller = 'worker' THEN session_id END) AS workers
 FROM attributed WHERE status = 'reported' AND root_id <> '' AND (
   (caller IN ('',
     -- codegen:LLMCaller=coordinator:start
     'coordinator'
     -- codegen:LLMCaller=coordinator:end
   ) AND session_id = root_id) OR
   (caller = 'worker' AND session_id <> root_id AND parent_session_id <> '') OR caller IN (
     -- codegen:LLMCaller.auxiliary:start
     'summarizer', 'cache_refresh'
     -- codegen:LLMCaller.auxiliary:end
   )
 ) GROUP BY root_id
), chats AS (
 SELECT s.id, s.activity_at, s.archived_at,
 COALESCE(a.nano_usd, 0) AS nano_usd, COALESCE(a.tokens, 0) AS tokens, COALESCE(a.workers, 0) AS workers,
 (instr(lower(COALESCE(NULLIF(trim(s.title), ''), 'Untitled session')), lower(?2)) > 0) AS matches
 FROM sessions s LEFT JOIN amounts a ON a.root_id = s.id
 WHERE s.project_id = ?1 AND s.parent_session_id IS NULL
)
