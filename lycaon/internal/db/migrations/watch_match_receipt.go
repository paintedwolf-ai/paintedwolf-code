package migrations

import _ "embed"

//go:embed watch_match_receipt.sql
var watchMatchReceiptSQL []byte

// WatchMatchReceipt adds the nullable receipt_handle column on watch_matches.
func WatchMatchReceipt() Part { return sqlPart(watchMatchReceiptSQL, 0) }
