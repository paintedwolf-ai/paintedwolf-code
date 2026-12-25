package commands

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// While the host cannot record how the files look, a command that can change
// them does not start, however the program reaches it. The person sees one
// notice, and the same request works once the store does.
func TestACommandWaitsForARecordedStart(t *testing.T) {
	p := newProgramHost(t)
	for name, program := range map[string]string{
		"alone":              `sh -c 'echo made > made.txt'`,
		"after other work":   `cat notes.txt; sh -c 'echo made > made.txt'`,
		"in a pipeline":      `cat notes.txt | sh -c 'cat > made.txt'`,
		"after a first try":  `sh -c 'echo made > made.txt' || sh -c 'echo again > made.txt'`,
		"in the background":  `sh -c 'echo made > made.txt' & wait`,
		"by a nested script": `bash -c "sh -c 'echo made > made.txt'"`,
	} {
		t.Run(name, func(t *testing.T) {
			s := p.program(t, program, "")
			made := filepath.Join(s.dir, "made.txt")
			_, err := s.h.DB.ExecContext(t.Context(), `CREATE TRIGGER unrecorded_start BEFORE INSERT ON source_command_windows
				BEGIN SELECT RAISE(ABORT, 'store failed'); END`)
			testutil.FailErr(t, "break the store", err)
			result, err := s.h.Sessions.Manager.Submissions.Prompt(t.Context(), s.session, "run the program")
			_, dropErr := s.h.DB.ExecContext(t.Context(), `DROP TRIGGER unrecorded_start`)
			testutil.FailErr(t, "repair the store", dropErr)
			testutil.FailErr(t, "run held turn", err)

			if _, err := os.Stat(made); !os.IsNotExist(err) {
				t.Fatalf("the command ran without a record: %v", err)
			}
			notice := string(wire.NoticeCodeCommandStartNotRecorded)
			if !result.IsCloseoutBlocked() || result.CloseoutBlocked.Code != notice || result.CloseoutBlocked.Notice == "" {
				t.Fatalf("held turn = %+v", result)
			}
			msgs, err := s.h.Store.Transcript.GetMessages(t.Context(), s.session)
			testutil.FailErr(t, "read transcript", err)
			notices, refusals := 0, 0
			for _, msg := range msgs {
				if msg.HostSignalID == notice {
					notices++
				}
				if msg.ToolResult != nil && msg.ToolResult.CommandProgram != nil && msg.ToolResult.CommandProgram.StopCode == policycode.CommandStartNotRecorded.String() {
					refusals++
				}
			}
			if notices != 1 || refusals != 1 {
				t.Fatalf("notices = %d, refused calls = %d, want one each", notices, refusals)
			}

			testutil.FailErr(t, "ask again", s.prompt(t.Context()))
			if _, err := os.Stat(made); err != nil {
				t.Fatalf("the command did not run once the store worked: %v", err)
			}
		})
	}
}
