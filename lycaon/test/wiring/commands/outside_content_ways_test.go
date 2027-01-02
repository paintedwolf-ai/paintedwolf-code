package commands

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

const outsidePage = "https://pages.example/one"

// waysOutOfACommand pass what FILE holds on to whatever reads the output of the
// whole. The project's check is to read FILE.
var waysOutOfACommand = []string{
	"cat FILE",
	"cat FILE | cat",
	"cat FILE | verify",
	"verify",
	"verify | cat",
	"cat FILE | tee copy.txt",
	"cat FILE > copy.txt; cat copy.txt",
	"cat FILE | tee copy.txt > /dev/null; cat copy.txt",
	"cat FILE 2>&1",
	"cat FILE >&2",
	"{ cat FILE; }",
	"( cat FILE )",
	"f() { cat FILE; }; f",
	"eval 'cat FILE'",
	"printf 'cat FILE\\n' > step.sh; source step.sh",
	"if true; then cat FILE; fi",
	"cat <(cat FILE)",
	"echo \"$(cat FILE)\"",
	"text=$(cat FILE); echo \"$text\"",
	"text=`cat FILE`; f() { printf '%s' \"$text\"; }; f",
	"echo \"$(verify)\"",
	"cat <<END\n$(cat FILE)\nEND",
	"cat <<< \"$(cat FILE)\"",
	"read -r line < FILE; echo \"$line\"",
	"while read -r line; do echo \"$line\"; done < FILE",
	"cat FILE | while read -r line; do echo \"$line\"; done",
	"for word in $(cat FILE); do echo \"$word\"; done",
	"echo FILE | xargs cat",
	"cat FILE | xargs echo",
	"find . -name FILE -exec cat {} \\;",
	"env cat FILE",
	"timeout 20 cat FILE",
	"{ cat FILE & wait; }",
	"cat FILE > copy.txt & wait; cat copy.txt",
	"python3 -c \"print(open('FILE').read())\"",
	"cat FILE | python3 -c 'import sys; print(sys.stdin.read())'",
	"python3 -c \"import subprocess; print(subprocess.run(['cat', 'FILE'], capture_output=True, text=True).stdout)\"",
	"python3 -c \"import subprocess; subprocess.run(['cat', 'FILE'])\"",
	"python3 -c \"import sys; print(sys.argv[1])\" \"$(cat FILE)\"",
}

// Content from outside is known as such wherever a command passes it on: in a
// file, through a pipe and in what the model reads. Content of the project is not.
func TestOutsideContentIsKnownHoweverACommandPassesItOn(t *testing.T) {
	p := newProgramHost(t)
	for _, way := range waysOutOfACommand {
		for _, outside := range []bool{true, false} {
			name := way
			if !outside {
				name += " (own)"
			}
			t.Run(name, func(t *testing.T) {
				s := p.withClient(t, programModel(nil), wire.CreateSessionRequest{}, "")
				s.h.SeedProgress(t, t.Context(), s.session)
				s.add(t, map[string]string{
					"page.txt": "words\n", ".paintedwolf/verify.yaml": "test: cat page.txt\n",
				})
				evidenceStore := store.NewSQL(s.h.DB).Evidence
				var root string
				testutil.FailErr(t, "read the folder", s.h.DB.QueryRowContext(t.Context(), `SELECT id FROM project_roots WHERE project_id = ? AND is_primary = 1`, s.project).Scan(&root))
				if outside {
					_, err := evidenceStore.CommitProgramHTTPProvenance(t.Context(), evidence.ProgramProvenanceTarget{SessionID: s.session, ChatSessionID: s.session},
						evidence.ProgramHTTPProvenance{Origins: []evidence.FileOrigin{{File: evidence.FileInRoot(root, "page.txt"), URLs: []string{outsidePage}}}})
					testutil.FailErr(t, "record the origin", err)
				}
				command := strings.ReplaceAll(way, "FILE", "page.txt")
				kept := "{ " + command + "\n} > kept.txt 2>&1\n"
				if text := s.runs(t, p, kept+"{ "+command+"\n} 2>&1 | cat > piped.txt"); strings.Contains(text, "Rejected") {
					t.Fatalf("refused: %s", text)
				}
				custody, err := evidenceStore.ExternalCustody(t.Context(), s.session, "")
				testutil.FailErr(t, "read the origins", err)
				for _, file := range []string{"kept.txt", "piped.txt"} {
					if held := slices.Contains(custody.Of(evidence.FileInRoot(root, file), nil).URLs, outsidePage); held != outside {
						t.Errorf("%s is known as from outside: %v", file, held)
					}
				}
				s.runs(t, p, command)
				read, err := evidenceStore.SessionUntrustedContentResult(t.Context(), s.session)
				testutil.FailErr(t, "read what the model saw", err)
				if read != outside {
					t.Errorf("the model read content from outside: %v", read)
				}
			})
		}
	}
}
