CREATE TABLE %[1]s %[3]s;
INSERT INTO %[1]s (%[4]s, owner_started) SELECT %[4]s, %[5]s FROM %[2]s;
UPDATE %[1]s
SET invoked = CASE
        WHEN status = 'running' OR (status = 'interrupted' AND invoked = 0) THEN NULL
        ELSE invoked
    END,
    failure_retryable = CASE
        WHEN failure_code = 'TOOL_OWNER_INTERRUPTED' THEN CASE WHEN recovery_policy = 'none' THEN 1 ELSE 0 END
        ELSE failure_retryable
    END
WHERE status = 'running'
   OR (status = 'interrupted' AND invoked = 0)
   OR failure_code = 'TOOL_OWNER_INTERRUPTED';
DROP TABLE %[2]s;
ALTER TABLE %[1]s RENAME TO %[2]s;
