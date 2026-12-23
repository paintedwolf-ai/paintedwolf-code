-- ?1 cutoff, ?2 batch size, then the kinds: ?3 abort intent, ?4 its worker link,
-- ?5 its job cancellation, ?6 its outcome, ?7 worker close.
-- An abort is unfinished while any of its receipts lacks the batch's outcome. It
-- then keeps every receipt a restarted host needs to finish it. An outcome leaves
-- only after the receipts it settles.
DELETE FROM worker_operations WHERE rowid IN (
  WITH abort_receipts AS MATERIALIZED (
    SELECT kind, receipt_json ->> '$.batch_id' AS batch_id, receipt_json ->> '$.worker_id' AS worker_id
    FROM worker_operations WHERE kind IN (?3, ?4, ?5, ?6)
  ), unfinished AS MATERIALIZED (
    SELECT DISTINCT i.batch_id FROM abort_receipts i WHERE i.kind != ?6
      AND NOT EXISTS (SELECT 1 FROM abort_receipts o WHERE o.kind = ?6 AND o.batch_id = i.batch_id)
  )
  SELECT op.rowid FROM worker_operations op
  WHERE op.created_at < ?1 AND CASE
    WHEN op.kind IN (?3, ?4, ?5) THEN NOT EXISTS (
      SELECT 1 FROM unfinished u WHERE u.batch_id = op.receipt_json ->> '$.batch_id')
    WHEN op.kind = ?6 THEN NOT EXISTS (
      SELECT 1 FROM abort_receipts a WHERE a.kind != ?6 AND a.batch_id = op.receipt_json ->> '$.batch_id')
    WHEN op.kind = ?7 THEN NOT EXISTS (
      SELECT 1 FROM abort_receipts w JOIN unfinished u ON u.batch_id = w.batch_id
      WHERE w.kind = ?4 AND w.worker_id = op.receipt_json ->> '$.worker_id')
    ELSE TRUE END
  ORDER BY op.rowid LIMIT ?2
)
