package commands

import (
	"fmt"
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
	key := run.bindVariable(t, sess, "SINK_KEY", secretKeyLines)
	run.seed(t, "named.txt", token+"\n")
	const unsafe, outside = "SECRET_REFERENCE_VALUE_UNSAFE", "SECRET_REFERENCE_OUTSIDE_SINK"
	cases := []struct {
		name, before, command, stop, want string
		mode                              os.FileMode
	}{
		{name: "new.env", command: "HOST=db; cat > new.env <<EOF\nAPI_KEY=$SINK_TOKEN\nHOST=$HOST\nAT=$(printf now)\nEOF", want: "API_KEY=" + sinkSentinel + "\nHOST=db\nAT=now\n", mode: 0o600},
		{name: "added.env", before: "A=1\n", command: "cat >> added.env <<EOF\nAPI_KEY=$SINK_TOKEN\nEOF", want: "A=1\nAPI_KEY=" + sinkSentinel + "\n", mode: 0o644},
		{name: "replaced.env", before: "A=1\n", command: "cat > replaced.env <<EOF\nAPI_KEY=${SINK_TOKEN}\nEOF", want: "API_KEY=" + sinkSentinel + "\n", mode: 0o644},
		{name: "multiline.txt", command: "cat > multiline.txt <<EOF\n$SINK_KEY\nEOF", want: secretKeyLines + "\n", mode: 0o600},
		{name: "between.txt", command: "cat > between.txt <<-EOF\n\tfirst\n\t$SINK_KEY\n\tlast\n\tEOF", want: "first\n" + secretKeyLines + "\nlast\n", mode: 0o600},
		{name: "string.txt", command: `cat > string.txt <<< "$SINK_KEY"`, want: secretKeyLines + "\n", mode: 0o600},
		{name: "typed.env", command: "cat > typed.env <<'EOF'\nAPI_KEY=" + token + "\nEOF", want: "API_KEY=" + sinkSentinel + "\n", mode: 0o600},
		{name: "quoted.env", command: "cat > quoted.env <<'EOF'\nAPI_KEY=$SINK_TOKEN\nEOF", want: "API_KEY=$SINK_TOKEN\n", mode: 0o644},
		{name: "escaped.env", command: "cat > escaped.env <<EOF\nAPI_KEY=\\$SINK_TOKEN\nEOF", want: "API_KEY=$SINK_TOKEN\n", mode: 0o644},
		{name: "line.env", before: "A=1\n", command: `echo "API_KEY=$SINK_TOKEN" >> line.env`, want: "A=1\nAPI_KEY=" + sinkSentinel + "\n", mode: 0o644},
		{name: "plain.env", command: `echo API_KEY=$SINK_TOKEN > plain.env`, want: "API_KEY=" + sinkSentinel + "\n", mode: 0o600},
		{name: "print.txt", command: `printf '%s\n' "$SINK_KEY" > print.txt`, want: secretKeyLines + "\n", mode: 0o600},
		{name: "print.env", command: `printf '%-4sAPI_KEY=%s\n' A= "$SINK_TOKEN" > print.env`, want: "A=  API_KEY=" + sinkSentinel + "\n", mode: 0o600},
		{name: "quiet.env", command: "cat > quiet.env <<EOF 2>/dev/null\nAPI_KEY=$SINK_TOKEN\nEOF", want: "API_KEY=" + sinkSentinel + "\n", mode: 0o600},
		{name: "over.env", before: "A=1\n", command: `echo "API_KEY=$SINK_TOKEN" >| over.env 2> over-errors.txt`, want: "API_KEY=" + sinkSentinel + "\n", mode: 0o644},
		{name: "locale.env", command: "LC_ALL=C cat > locale.env <<EOF\nAPI_KEY=$SINK_TOKEN\nEOF", want: "API_KEY=" + sinkSentinel + "\n", mode: 0o600},
		{name: "both.env", command: `echo "API_KEY=$SINK_TOKEN" > both.env 2>&1`, want: "API_KEY=" + sinkSentinel + "\n", mode: 0o600},
		{name: "all.env", command: `echo "API_KEY=$SINK_TOKEN" &> all.env`, want: "API_KEY=" + sinkSentinel + "\n", mode: 0o600},
		{name: "star.env", command: `printf '%*sAPI_KEY=%s\n' -4 A= "$SINK_TOKEN" > star.env`, want: "A=  API_KEY=" + sinkSentinel + "\n", mode: 0o600},
		{name: "first.env", command: `printf '%s=%c\n' K "$SINK_TOKEN" > first.env`, stop: "SECRET_VALUE_OPAQUE"},
		{name: "padded.env", command: `printf '%*s\n' 80 "$SINK_TOKEN" > padded.env`, want: fmt.Sprintf("%80s\n", sinkSentinel), mode: 0o600},
		{name: "single.env", command: `echo 'API_KEY=$SINK_TOKEN' > single.env`, want: "API_KEY=$SINK_TOKEN\n", mode: 0o644},
		{name: "cut.env", command: `printf '%.5s\n' "$SINK_TOKEN" > cut.env`, stop: "SECRET_VALUE_OPAQUE"},
		{name: "named-key.env", command: `echo "KEY=$SINK_KEY" > named-key.env`, stop: unsafe},
		{name: "echoed.env", command: `echo "FOUND=$(cat named.txt)" > echoed.env; echo "$SINK_TOKEN" "$(cat named.txt)" > echoed.env`, stop: outside, want: "FOUND=" + token + "\n"},
		{name: "joined.env", command: "printf '%s %s%s\n' \"$SINK_TOKEN\" '" + key[:20] + "' '" + key[20:] + "' > joined.env", stop: outside},
		{name: "inline.env", command: "cat > inline.env <<EOF\nKEY=$SINK_KEY\nEOF", stop: unsafe},
		{name: "indented.yaml", command: "cat > indented.yaml <<EOF\nkey: |\n  $SINK_KEY\nEOF", stop: unsafe},
		{name: "open.txt", before: "unfinished", command: "cat >> open.txt <<EOF\n$SINK_KEY\nEOF", stop: unsafe, want: "unfinished"},
		{name: "read.env", command: "cat > read.env <<EOF\nAPI_KEY=$SINK_TOKEN\nFOUND=$(cat named.txt)\nEOF", stop: outside},
		{name: "assigned.env", command: "FOUND=$(cat named.txt); cat > assigned.env <<EOF\nFOUND=$FOUND\nEOF", want: "FOUND=" + token + "\n"},
		{name: "piped.env", command: "cat <<EOF | tee piped.env\nAPI_KEY=$SINK_TOKEN\nEOF", want: "API_KEY=" + sinkSentinel + "\n", mode: 0o600},
	}
	const readBack = "cat new.env; head -3 multiline.txt; grep -h q7Rk multiline.txt between.txt; tail -n 2 string.txt"
	for _, tc := range cases {
		if tc.before != "" {
			run.seed(t, tc.name, tc.before)
		}
		run.script.Steps = append(run.script.Steps, wiring.CitableStep{Command: tc.command})
		if tc.stop != "" {
			// Refusals of one kind in a row end the turn.
			run.script.Steps = append(run.script.Steps, wiring.CitableStep{Command: readBack})
		}
	}
	_, err := run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "write the files")
	testutil.FailErr(t, "prompt", err)
	all := run.outcomes(t)
	if len(all) != len(run.script.Steps) {
		run.logResults(t)
		t.Fatalf("outcomes = %d, want %d", len(all), len(run.script.Steps))
	}
	var outcomes []programOutcome
	for i, step := range run.script.Steps {
		if step.Command != readBack {
			outcomes = append(outcomes, all[i])
		} else if all[i].stopCode != "" {
			t.Errorf("reading the files back stopped with %q", all[i].stopCode)
		}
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
	lines := strings.Split(secretKeyLines, "\n")
	headingShown := false
	for m, message := range messages {
		// The first and the last line say what the block holds, which is public.
		headingShown = headingShown || message.Role == "tool" && strings.Contains(message.Content, lines[0])
		for n := 1; n < len(lines)-1; n++ {
			if strings.Contains(message.Content, lines[n]) {
				t.Errorf("line %d of the key reached message %d (%s)", n+1, m+1, message.Role)
			}
		}
	}
	if !headingShown {
		t.Error("reading the key back hid its heading, which is the same in every key")
	}
	if t.Failed() {
		run.logResults(t)
	}
}
