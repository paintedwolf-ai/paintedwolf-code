FROM wait_leases
 WHERE worker_job_id = ? AND status = 'armed'
   AND EXISTS (SELECT 1 FROM worker_jobs j WHERE j.id = wait_leases.worker_job_id AND j.status = 'waiting')
   AND EXISTS (
     SELECT 1
     FROM worker_rounds r
     JOIN workers w ON w.id = r.worker_id
     JOIN worker_messages m ON m.worker_id = r.worker_id AND m.round_ordinal = r.ordinal AND m.recipient_role = 'worker'
     WHERE r.job_id = wait_leases.worker_job_id AND r.settled_at IS NULL
       AND m.seq > COALESCE(r.instruction_last_seq, 0)
       AND m.seq > COALESCE((
         SELECT MAX(d.delivered_through_seq) FROM worker_message_deliveries d
         WHERE d.worker_id = w.id AND d.recipient_session_id = w.child_session_id
       ), 0)
   )
