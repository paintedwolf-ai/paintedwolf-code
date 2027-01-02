package logview

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/debugpaths"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A capture without its own LLM file is read through the writer's redirect. A
// new capture must neither replay that file nor hide the capture's own file
// once it appears.
func TestLiveFollowKeepsEachFilePositionAcrossCaptures(t *testing.T) {
	testutil.IsolateHome(t)
	t.Setenv(debugpaths.SessionDirEnv, "")
	for _, file := range debugpaths.Files() {
		if file.FileEnv != "" {
			t.Setenv(file.FileEnv, "")
		}
	}
	redirect := filepath.Join(t.TempDir(), "llm-requests.jsonl")
	llm, _ := debugpaths.Entry(debugpaths.KindLLM)
	t.Setenv(llm.FileEnv, redirect)

	say := func(path, session, text string) {
		t.Helper()
		writeChunkFile(t, path, `{"session_id":"`+session+`","agent_type":"coordinator","iteration":1,"messages":[{"id":"`+text+`","role":"assistant","content":"`+text+`"}]}`+"\n", true)
	}
	pointLatest := func(name string) string {
		t.Helper()
		dir := debugpaths.SessionDir(name)
		testutil.FailErr(t, "create capture", os.MkdirAll(dir, 0o755))
		if err := os.Remove(debugpaths.LatestLink()); err != nil && !os.IsNotExist(err) {
			testutil.FailErr(t, "remove latest", err)
		}
		testutil.FailErr(t, "point latest", os.Symlink(dir, debugpaths.LatestLink()))
		return dir
	}
	expect := func(live *LiveFollow, step string, want ...string) {
		t.Helper()
		live.Refresh()
		var got []string
		for _, event := range live.Poll() {
			got = append(got, event.Summary)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s: events = %q, want %q", step, got, want)
		}
	}

	say(redirect, "earlier-run", "redirected before following")
	first := pointLatest("20260622T203110Z")
	say(filepath.Join(first, llm.Name), "first", "local before following")
	live := NewLiveFollow()
	expect(live, "attach")
	say(filepath.Join(first, llm.Name), "first", "local live")
	expect(live, "own file", "local live")

	pointLatest("20260622T203210Z")
	expect(live, "switch to the redirected file")
	say(redirect, "second", "redirected live")
	expect(live, "redirected file", "redirected live")

	third := pointLatest("20260622T203310Z")
	say(redirect, "second", "redirected across the switch")
	expect(live, "switch with the same redirected file", "redirected across the switch")

	say(filepath.Join(third, llm.Name), "third", "own file appeared")
	expect(live, "own file appears in the same capture", "own file appeared")
}

// Listing and following must agree on which lines count, or a followed row's
// number opens another prompt.
func TestListedAndFollowedRowsShareTheLineLimit(t *testing.T) {
	const limit = 64
	line := func(session string, size int) string {
		body := `{"session_id":"` + session + `","agent_type":"`
		return body + strings.Repeat("a", size-len(body)-len(`"}`)) + `"}`
	}
	content := line("exact", limit) + "\n" +
		line("over", limit+1) + "\n" +
		line("exact-crlf", limit) + "\r\n" +
		line("over-crlf", limit+1) + "\r\n" +
		"\n" + line("last", limit) + "\n"
	path := filepath.Join(t.TempDir(), "llm-requests.jsonl")
	writeChunkFile(t, path, content, false)

	listed, err := readJSONLBounded[LLMRecord](strings.NewReader(content), limit)
	testutil.FailErr(t, "list rows", err)
	tail := NewTailer[LLMRecord](path, true)
	tail.SetMaxLineBytes(limit)
	followed, _, err := tail.PollChunk(DefaultFollowChunkBytes, DefaultFollowChunkRecords)
	testutil.FailErr(t, "follow rows", err)

	want := []string{"exact", "exact-crlf", "last"}
	for name, rows := range map[string][]LLMRecord{"listed": listed, "followed": followed} {
		var got []string
		for _, row := range rows {
			got = append(got, row.SessionID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s rows = %q, want %q", name, got, want)
		}
	}
}
