package prompts

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// For every session mode, unset and an undeclared one: a declared mode keeps
// its value, unset is agent, and an undeclared mode is refused.
func TestReaderSessionModeFollowsVocabulary(t *testing.T) {
	for _, mode := range api.AllSessionModeValues() {
		got, err := readerSessionMode(" " + string(mode) + " ")
		if err != nil || got != mode {
			t.Fatalf("%q: got %q, %v", mode, got, err)
		}
	}
	if got, err := readerSessionMode(""); err != nil || got != api.SessionModeAgent {
		t.Fatalf("unset: got %q, %v", got, err)
	}
	for _, unknown := range []string{"undeclared", "ASK"} {
		if _, err := readerSessionMode(unknown); err == nil {
			t.Fatalf("%q accepted", unknown)
		}
	}
}
