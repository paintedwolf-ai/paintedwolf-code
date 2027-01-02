, eligible AS MATERIALIZED (
 SELECT * FROM buckets WHERE status IN (
   -- codegen:LLMCallStatus.settled:start
   'reported', 'unknown'
   -- codegen:LLMCallStatus.settled:end
 ) AND (
 bucket LIKE '@%' OR status = 'unknown' OR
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
 )
), workers AS (
 SELECT bucket, COUNT(DISTINCT session_id) AS tasks FROM eligible
 WHERE status = 'reported' AND caller = 'worker' GROUP BY bucket
)
SELECT e.bucket, e.status, e.caller, e.pricing_source, COALESCE(NULLIF(MAX(rtrim(e.priced_as_of, 'Z')), '') || 'Z', ''), e.usage_source, e.no_charge, e.priced,
 SUM(e.call_count), SUM(e.prompt_tokens), SUM(e.completion_tokens), SUM(e.cache_read_tokens), SUM(e.cache_write_tokens),
 SUM(e.unpriced_tokens), SUM(e.cache_savings_nano_usd), SUM(e.unpriced_cache_tokens), SUM(e.estimated_nano_usd), COALESCE(w.tasks,0)
FROM eligible e LEFT JOIN workers w ON w.bucket = e.bucket
GROUP BY e.bucket, e.status, e.caller, e.pricing_source, e.usage_source, e.no_charge, e.priced
