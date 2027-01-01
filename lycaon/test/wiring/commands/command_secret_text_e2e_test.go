package commands

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

const secretKeyLines = "-----BEGIN SINK KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASC\nq7Rk2vXz81LmPd4TnWc6YbHs9JfUe3Ga\n-----END SINK KEY-----"

// bindVariable stores a generated value the program reads as $variable.
func (r *secretSinkRun) bindVariable(t *testing.T, sess *wire.Session, variable, value string) string {
	t.Helper()
	put, err := r.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Put(t.Context(), secretcap.PutRequest{
		ProjectID: sess.ProjectID, ChatSessionID: r.session, SessionID: r.session, OperationID: uuid.NewString(),
		Name: "text " + variable, Variable: variable, Purpose: "text file test", Scope: secretcap.ScopeChat, Origin: secretcap.OriginGenerated, Value: value,
		Format: secretcap.FormatAlphanumeric, EntropyBits: 128,
	})
	testutil.FailErr(t, "put secret", err)
	return put.Metadata.Reference
}

// A text the program states itself is saved with the values its secret
// variables stand for; any other text keeps its references out of a file.
func TestCommandSavesAStatedTextWithItsSecrets(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	token := run.bindVariable(t, sess, "SINK_TOKEN", sinkSentinel)
	run.bindVariable(t, sess, "SINK_KEY", secretKeyLines)
	run.seed(t, "named.txt", token+"\n")
	const unsafe, outside = "SECRET_REFERENCE_VALUE_UNSAFE", "SECRET_REFERENCE_OUTSIDE_SINK"
	cases := []struct {
		name, before, command, stop, want string
		mode                              os.FileMode
	}{
		{name: "new.env", command: "HOST=db; cat > new.env <<EOF\nAPI_KEY=$SINK_TOKEN\nHOST=$HOST\nAT=$(printf now)\nEOF", want: "API_KEY=" + sinkSentinel + "\nHOST=db\nAT=now\n", mode: 0o600},
		{name: "added.env", before: "A=1\n", command: "cat >> added.env <<EOF\nAPI_KEY=$SINK_TOKEN\nEOF", want: "A=1\nAPI_KEY=" + sinkSentinel + "\n", mode: 0o644},
		{name: "replaced.env", before: "A=1\n", command: "cat > replaced.env <<EOF\nAPI_KEY=${SINK_TOKEN}\nEOF", want: "API_KEY=" + sinkSentinel + "\n", mode: 0o644},
		{name: "key.pem", command: "cat > key.pem <<EOF\n$SINK_KEY\nEOF", want: secretKeyLines + "\n", mode: 0o600},
		{name: "between.txt", command: "cat > between.txt <<-EOF\n\tfirst\n\t$SINK_KEY\n\tlast\n\tEOF", want: "first\n" + secretKeyLines + "\nlast\n", mode: 0o600},
		{name: "string.pem", command: `cat > string.pem <<< "$SINK_KEY"`, want: secretKeyLines + "\n", mode: 0o600},
		{name: "typed.env", command: "cat > typed.env <<'EOF'\nAPI_KEY=" + token + "\nEOF", want: "API_KEY=" + sinkSentinel + "\n", mode: 0o600},
		{name: "quoted.env", command: "cat > quoted.env <<'EOF'\nAPI_KEY=$SINK_TOKEN\nEOF", want: "API_KEY=$SINK_TOKEN\n", mode: 0o644},
		{name: "escaped.env", command: "cat > escaped.env <<EOF\nAPI_KEY=\\$SINK_TOKEN\nEOF", want: "API_KEY=$SINK_TOKEN\n", mode: 0o644},
		{name: "inline.env", command: "cat > inline.env <<EOF\nKEY=$SINK_KEY\nEOF", stop: unsafe},
		{name: "indented.yaml", command: "cat > indented.yaml <<EOF\nkey: |\n  $SINK_KEY\nEOF", stop: unsafe},
		{name: "open.txt", before: "unfinished", command: "cat >> open.txt <<EOF\n$SINK_KEY\nEOF", stop: unsafe, want: "unfinished"},
		{name: "read.env", command: "cat > read.env <<EOF\nAPI_KEY=$SINK_TOKEN\nFOUND=$(cat named.txt)\nEOF", stop: outside},
		{name: "assigned.env", command: "FOUND=$(cat named.txt); cat > assigned.env <<EOF\nFOUND=$FOUND\nEOF", stop: outside},
		{name: "piped.env", command: "cat <<EOF | tee piped.env\nAPI_KEY=$SINK_TOKEN\nEOF", stop: outside},
		{name: "function.env", command: "cat() { base64; }; cat > function.env <<EOF\nAPI_KEY=$SINK_TOKEN\nEOF", stop: outside},
	}
	for _, tc := range cases {
		if tc.before != "" {
			run.seed(t, tc.name, tc.before)
		}
		run.script.Steps = append(run.script.Steps, wiring.CitableStep{Command: tc.command})
	}
	run.script.Steps = append(run.script.Steps, wiring.CitableStep{Command: "cat new.env; head -3 key.pem; grep -h q7Rk key.pem between.txt; tail -n 2 string.pem"})
	_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "write the files")
	testutil.FailErr(t, "prompt", err)
	outcomes := run.outcomes(t)
	if len(outcomes) != len(cases)+1 {
		run.logResults(t)
		t.Fatalf("outcomes = %d, want %d", len(outcomes), len(cases)+1)
	}
	for i, tc := range cases {
		if outcomes[i].stopCode != tc.stop {
			t.Errorf("%s stopped with %q, want %q", tc.name, outcomes[i].stopCode, tc.stop)
		}
		path := filepath.Join(run.dir, tc.name)
		info, err := os.Stat(path)
		if err != nil {
			if tc.want != "" {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		if got := run.file(t, path); got != tc.want {
			t.Errorf("%s holds %d bytes, want %d", tc.name, len(got), len(tc.want))
		}
		if tc.mode != 0 && info.Mode().Perm() != tc.mode {
			t.Errorf("%s mode = %v, want %v", tc.name, info.Mode().Perm(), tc.mode)
		}
	}
	messages, err := run.h.Store.Transcript.GetMessages(t.Context(), run.session)
	testutil.FailErr(t, "messages", err)
	for _, message := range messages {
		for _, line := range strings.Split(secretKeyLines, "\n") {
			if strings.Contains(message.Content, line) {
				t.Fatalf("a line of the key reached the %s transcript", message.Role)
			}
		}
	}
	if t.Failed() {
		run.logResults(t)
	}
}
