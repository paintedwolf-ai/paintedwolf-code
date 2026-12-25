CREATE TABLE %[1]s %[3]s;
INSERT INTO %[1]s (%[4]s, owner_started) SELECT %[4]s, %[5]s FROM %[2]s;
UPDATE %[1]s
SET invoked = NULL,
    failure_retryable = CASE
        WHEN status = 'interrupted' THEN CASE WHEN recovery_policy = 'none' THEN 1 ELSE 0 END
        ELSE failure_retryable
    END
WHERE status = 'running' OR (status = 'interrupted' AND invoked = 0);
DROP TABLE %[2]s;
ALTER TABLE %[1]s RENAME TO %[2]s;
