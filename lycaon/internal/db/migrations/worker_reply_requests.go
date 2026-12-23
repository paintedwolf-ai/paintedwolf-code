package migrations

import _ "embed"

//go:embed worker_reply_requests.sql
var workerReplyRequestsSQL []byte

// WorkerReplyRequests adds multi-target reply links and reply request
// lifecycle tracking for worker messages.
func WorkerReplyRequests() Part { return sqlPart(workerReplyRequestsSQL, 0) }
