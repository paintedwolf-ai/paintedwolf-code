-- Multi-target reply links from one message to one or more earlier messages
-- on the same worker.
CREATE TABLE worker_message_replies (
    worker_id TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
    message_seq INTEGER NOT NULL CHECK (message_seq > 0),
    reply_to_seq INTEGER NOT NULL CHECK (reply_to_seq > 0 AND reply_to_seq < message_seq),
    PRIMARY KEY (worker_id, message_seq, reply_to_seq),
    FOREIGN KEY (worker_id, message_seq) REFERENCES worker_messages(worker_id, seq) ON DELETE CASCADE,
    FOREIGN KEY (worker_id, reply_to_seq) REFERENCES worker_messages(worker_id, seq)
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_worker_message_replies_target ON worker_message_replies(worker_id, reply_to_seq);

CREATE TRIGGER worker_message_replies_immutable BEFORE UPDATE ON worker_message_replies
BEGIN SELECT RAISE(ABORT, 'worker message replies are immutable'); END;

-- Reply request lifecycle for messages stored with needs_reply = 1. A request
-- opens waiting and closes once: answered by an opposite-side message naming
-- it in reply_to, or ended when the worker is closed.
CREATE TABLE worker_reply_requests (
    worker_id TEXT NOT NULL REFERENCES workers(id) ON DELETE CASCADE,
    seq INTEGER NOT NULL CHECK (seq > 0),
    state TEXT NOT NULL DEFAULT 'waiting' CHECK (state IN ('waiting', 'answered', 'ended')),
    closed_by TEXT NOT NULL DEFAULT '',
    closed_at TEXT,
    answer_seq INTEGER,
    PRIMARY KEY (worker_id, seq),
    CHECK ((state = 'waiting') = (closed_at IS NULL)),
    CHECK ((state = 'waiting') = (closed_by = '')),
    CHECK ((state = 'answered') = (answer_seq IS NOT NULL)),
    CHECK (answer_seq IS NULL OR answer_seq > seq),
    FOREIGN KEY (worker_id, seq) REFERENCES worker_messages(worker_id, seq) ON DELETE CASCADE,
    FOREIGN KEY (worker_id, answer_seq) REFERENCES worker_messages(worker_id, seq)
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_worker_reply_requests_waiting ON worker_reply_requests(worker_id, seq) WHERE state = 'waiting';

CREATE TRIGGER worker_reply_requests_close_once BEFORE UPDATE ON worker_reply_requests
WHEN OLD.state != 'waiting'
    OR NEW.worker_id IS NOT OLD.worker_id
    OR NEW.seq IS NOT OLD.seq
BEGIN SELECT RAISE(ABORT, 'a closed reply request cannot change'); END;
