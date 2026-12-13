package messageview

import (
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// HistoryCoverageNoticeID is the base message ID for a host history omission
// notice. Multi-gap projections suffix earlier notices as
// "<HistoryCoverageNoticeID>:<from>:<through>".
const HistoryCoverageNoticeID = "host-history-coverage"

// IsHistoryCoverageNoticeID reports whether id names a host history coverage
// omission notice (either the base ID, the legacy notice ID, or a distinct
// interval-suffixed ID).
func IsHistoryCoverageNoticeID(id string) bool {
	if id == HistoryCoverageNoticeID || id == "host-history-coverage-notice" {
		return true
	}
	rest, ok := strings.CutPrefix(id, HistoryCoverageNoticeID+":")
	if !ok {
		return false
	}
	fromStr, throughStr, ok := strings.Cut(rest, ":")
	if !ok {
		return false
	}
	from, err1 := strconv.ParseInt(fromStr, 10, 64)
	through, err2 := strconv.ParseInt(throughStr, 10, 64)
	return err1 == nil && err2 == nil && from > 0 && through >= from
}

// IsHistoryCoverageNotice reports whether msg is a host-authored system
// history coverage omission notice (never a user, assistant, tool, or
// canonical transcript row whose ID happens to match).
func IsHistoryCoverageNotice(msg api.Message) bool {
	return msg.Ord <= 0 &&
		msg.Role == api.MessageRoleSystem &&
		msg.Origin == api.MessageOriginHost &&
		IsHistoryCoverageNoticeID(msg.ID)
}

// MessageWindow selects a bounded tail, backward page, or ascending ordinal suffix.
type MessageWindow struct {
	AfterOrd  int64
	BeforeOrd int64
	Limit     int
	After     bool
}

// SourceTurn identifies a permanent human turn and its canonical opener.
type SourceTurn struct {
	Number           int
	OpeningMessageID string
}
