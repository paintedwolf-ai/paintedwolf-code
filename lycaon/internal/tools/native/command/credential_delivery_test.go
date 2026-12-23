package command_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

type credentialDeliveries struct {
	reads []tools.CredentialFileRead
	err   error
}

func (*credentialDeliveries) Start(string)                                      {}
func (*credentialDeliveries) Current(context.Context, string) (bool, error)     { return true, nil }
func (*credentialDeliveries) Await(context.Context, tools.CredentialWait) error { return nil }
func (*credentialDeliveries) ForgetProject(context.Context, string) error       { return nil }
func (*credentialDeliveries) RetryCoverage(string)                              {}
func (*credentialDeliveries) Authored(context.Context, tools.AuthoredCredentialValues) error {
	return nil
}

func (d *credentialDeliveries) Delivered(_ context.Context, read tools.CredentialFileRead) error {
	if d.err != nil {
		return d.err
	}
	d.reads = append(d.reads, read)
	return nil
}

// Text a command returns from a credential file is recorded as the session's
// exposure to that file, and withheld when the record fails.
func TestCommandOutputRecordsCredentialFileDelivery(t *testing.T) {
	const line = "MODE=fixture-canary"
	for name, tc := range map[string]struct{ command, want string }{
		"whole file":         {"cat .env", line + "\nREGION=north\n"},
		"numbered lines":     {"cat -n .env", line + "\nREGION=north\n"},
		"one line":           {"head -n 1 .env", line + "\n"},
		"matching line":      {"grep MODE .env", line + "\n"},
		"through a pipe":     {"cat .env | head -n 1", line + "\n"},
		"beside other files": {"cat notes.txt .env", line + "\nREGION=north\n"},
		"a count":            {"wc -l .env", ""},
		"another file":       {"cat notes.txt", ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := programtest.New(t, programtest.Options{})
			testutil.FailErr(t, "write credential file", os.WriteFile(filepath.Join(f.Dir, ".env"), []byte(line+"\nREGION=north\n"), 0o600))
			testutil.FailErr(t, "write notes", os.WriteFile(filepath.Join(f.Dir, "notes.txt"), []byte("plain\n"), 0o600))
			recorder := &credentialDeliveries{}
			f.Context = func(_ string, tc *tools.ToolContext) { tc.Effects.CredentialFiles = recorder }
			_, err := f.Call(t, t.Context(), tc.command)
			testutil.FailErr(t, tc.command, err)
			var delivered strings.Builder
			for _, read := range recorder.reads {
				if read.Path != ".env" || read.RootID == "" || read.SessionID != f.Session {
					t.Fatalf("recorded %+v, want .env under its root for this session", read)
				}
				delivered.WriteString(read.Content)
			}
			if delivered.String() != tc.want {
				t.Fatalf("recorded %q, want %q", delivered.String(), tc.want)
			}

			refused := errors.New("fixture delivery refusal")
			recorder.err = refused
			result, err := f.Call(t, t.Context(), tc.command)
			if tc.want == "" {
				testutil.FailErr(t, "output without credential text", err)
				return
			}
			if !errors.Is(err, refused) || strings.Contains(result, line) {
				t.Fatalf("result = %q, err = %v, want the refusal without the text", result, err)
			}
		})
	}
}
