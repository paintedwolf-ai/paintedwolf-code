package docedit

import (
	"encoding/json"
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

// Letters that look like an escape stay letters, behind any number of
// backslashes, and the separators they name stay themselves.
func TestJSONKeepsBackslashesBeforeSeparatorNames(t *testing.T) {
	for _, name := range []string{"u2028", "u2029"} {
		for _, text := range []string{`\` + name, `\\` + name, `\\\` + name, "\u2028" + `\` + name + "\u2029"} {
			doc, err := OpenJSON(`{"a": 1}`)
			testutil.FailErr(t, "open", err)
			now := &Value{Kind: Mapping, Members: []Member{{Key: text, KeyKind: String, Value: &Value{Kind: String, Text: text}}}}
			got, err := doc.Edit(doc.Values(), []Result{{Value: now}}, func(text string) ([]*Value, error) {
				again, err := OpenJSON(text)
				if err != nil {
					return nil, err
				}
				return again.Values(), nil
			})
			testutil.FailErr(t, "edit", err)
			var read map[string]string
			testutil.FailErr(t, "decode "+got, json.Unmarshal([]byte(got), &read))
			if read[text] != text || len(read) != 1 {
				t.Errorf("%q was written as %s", text, got)
			}
		}
	}
}
