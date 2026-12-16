package invocation

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
)

// ReceiptOriginReader looks up the recorded origin of one invocation receipt.
type ReceiptOriginReader struct {
	database db.DBTX
}

// NewReceiptOriginReader returns a receipt origin reader backed by database.
func NewReceiptOriginReader(database db.DBTX) ReceiptOriginReader {
	return ReceiptOriginReader{database: database}
}

// VerifyReceiptOrigin returns the recorded tool_name and args_digest for one
// invocation receipt scoped to sessionID.
func (r ReceiptOriginReader) VerifyReceiptOrigin(ctx context.Context, sessionID, receiptID string) (toolName, argsDigest string, ok bool, err error) {
	if r.database == nil {
		return "", "", false, fmt.Errorf("invocation receipt reader database is not configured")
	}
	sessionID = strings.TrimSpace(sessionID)
	receiptID = strings.TrimSpace(receiptID)
	if sessionID == "" || receiptID == "" {
		return "", "", false, nil
	}
	err = r.database.QueryRowContext(ctx, `SELECT tool_name, args_digest FROM invocation_receipts WHERE id = ? AND session_id = ?`, receiptID, sessionID).Scan(&toolName, &argsDigest)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return toolName, argsDigest, true, nil
}
