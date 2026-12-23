package docedit

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A bounded layout is the unbounded one or nothing, at every limit.
func TestReindentNeverReturnsPartOfADocument(t *testing.T) {
	const text = "{\"a\": [1.10, {\"b\": \"x\"}], \"c\": {}, \"d\": []}\n"
	whole, err := ReindentJSON(text, "\t", 0)
	testutil.FailErr(t, "lay out without a limit", err)
	for limit := int64(1); limit < int64(len(whole)); limit++ {
		got, err := ReindentJSON(text, "\t", limit)
		var over *ErrLimit
		if !errors.As(err, &over) || got != "" || over.Limit != limit || over.Observed <= limit {
			t.Fatalf("limit %d of %d: text=%q err=%v", limit, len(whole), got, err)
		}
	}
	if got, err := ReindentJSON(text, "\t", int64(len(whole))); err != nil || got != whole {
		t.Fatalf("the exact size was refused: %q %v", got, err)
	}
}
