package command_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestProcessAgeSelectionDoesNotClaimUnobservedNativeJob(t *testing.T) {
	f := newProgramFixture(t)
	f.Runtime.Owners = func(tools.ToolContext, *projectpaths.ProgramPaths, *toolcontract.ProgramMemory, tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		return command.ProgramOwners{Natives: map[string]command.NativeOperation{"head": {
			Tool: "read",
			Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
				bound, err := commandprogram.CatalogBinder{}.Bind(catalogSpec("head"), request.Argv)
				if err != nil {
					return command.NativePrepared{}, err
				}
				return command.NativePrepared{Review: bound.Review("read"), Invoke: func(ctx context.Context, _ tools.ToolContext, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
					<-ctx.Done()
					return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
				}}, nil
			},
		}}}, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	out, err := f.call(t, ctx, `head -n 7391 & job=$!; pgrep -n -f -x 'head -n 7391'; found=$?; pkill -o -f -x 'head -n 7391'; stopped=$?; kill "$job"; wait "$job"; waited=$?; external -- /bin/echo "found=$found stopped=$stopped waited=$waited"`)
	testutil.FailErr(t, "select native job without OS age", err)
	got := decodeOutcome(t, out)
	if got.Status != 0 || got.Stdout != "found=1 stopped=1 waited=143\n" || got.Stderr != "" {
		t.Fatalf("unobserved-age selection changed the job: %+v", got)
	}
}

func TestProgramShellProcessInspectionAndOwnership(t *testing.T) {
	f := newProgramFixture(t)
	// A slow machine must not hand the program back before it has printed.
	f.Runtime.Clock = programtest.NewManualClock()

	// Start a foreign host process outside the session: ps and pgrep list only
	// the session's own processes, pkill finds nothing to match, and kill of
	// its named PID refuses with PROCESS_NOT_OWNED.
	foreignCmd := exec.Command("/bin/sleep", "30")
	testutil.FailErr(t, "start foreign process", foreignCmd.Start())
	t.Cleanup(func() {
		_ = foreignCmd.Process.Kill()
		_ = foreignCmd.Wait()
	})
	foreignPID := strconv.Itoa(foreignCmd.Process.Pid)

	// Launch a session-owned external background job; $! must be its real OS PID
	// and accepted by kill and wait, while unfiltered ps aux, ps -ef and
	// pgrep -f -a listings include it in their PID column and omit the foreign
	// process's PID.
	prog := `external -- /bin/sleep 30 & bgpid=$!; ` +
		`external -- /bin/echo "bgpid=$bgpid"; ` +
		`external -- /bin/echo "===ps-aux==="; ` +
		`ps aux; ` +
		`external -- /bin/echo "===ps-ef==="; ` +
		`ps -ef; ` +
		`external -- /bin/echo "===pgrep==="; ` +
		`pgrep -f -a "sleep 30"; ` +
		`external -- /bin/echo "===end==="; ` +
		`kill "$bgpid"; wait "$bgpid"; external -- /bin/echo "waited=$?"`
	out, err := f.call(t, t.Context(), prog)
	testutil.FailErr(t, "run process inspection and $! lifecycle", err)
	outcome := decodeOutcome(t, out)
	if outcome.Refusal != nil || outcome.Status != 0 {
		t.Fatalf("unexpected outcome: %+v", outcome)
	}
	var bgPID string
	for _, line := range strings.Split(outcome.Stdout, "\n") {
		if after, ok := strings.CutPrefix(line, "bgpid="); ok {
			bgPID = strings.TrimSpace(after)
			break
		}
	}
	if bgPID == "" {
		t.Fatalf("missing bgpid in stdout: %q", outcome.Stdout)
	}
	if pidNum, convErr := strconv.Atoi(bgPID); convErr != nil || pidNum <= 0 {
		t.Fatalf("expected $! for external background job to be numeric OS PID, got %q", bgPID)
	}
	for _, sec := range []struct {
		name           string
		startMarker    string
		endMarker      string
		pidCol         int
		expectedHeader string
	}{
		{name: "ps aux", startMarker: "===ps-aux===", endMarker: "===ps-ef===", pidCol: 1, expectedHeader: "USER"},
		{name: "ps -ef", startMarker: "===ps-ef===", endMarker: "===pgrep===", pidCol: 1, expectedHeader: "UID"},
		{name: "pgrep -f -a", startMarker: "===pgrep===", endMarker: "===end===", pidCol: 0},
	} {
		body, secErr := extractLabeledSection(outcome.Stdout, sec.startMarker, sec.endMarker)
		if secErr != nil {
			t.Fatalf("%s section: %v in %q", sec.name, secErr, outcome.Stdout)
		}
		pids, parseErr := parseProcessListingPIDs(body, sec.pidCol, sec.expectedHeader)
		if parseErr != nil {
			t.Fatalf("parse %s PIDs: %v\nsection:\n%s", sec.name, parseErr, body)
		}
		if !slices.Contains(pids, bgPID) {
			t.Fatalf("%s PID column %v missing owned bgpid %s\nsection:\n%s", sec.name, pids, bgPID, body)
		}
		if slices.Contains(pids, foreignPID) {
			t.Fatalf("%s PID column %v unexpectedly contains foreign PID %s\nsection:\n%s", sec.name, pids, foreignPID, body)
		}
	}
	if !strings.Contains(outcome.Stdout, "[session job") {
		t.Fatalf("expected ps/pgrep output to mark session-owned job in %q", outcome.Stdout)
	}
	if !strings.Contains(outcome.Stdout, "waited=143") {
		t.Fatalf("expected kill $! and wait $! to settle with 143 in %q", outcome.Stdout)
	}

	// Signalling a live non-session process via kill or pkill must refuse with PROCESS_NOT_OWNED.
	killForeignOut, err := f.call(t, t.Context(), "kill "+foreignPID)
	testutil.FailErr(t, "kill foreign process", err)
	killForeign := decodeOutcome(t, killForeignOut)
	if killForeign.Refusal == nil || killForeign.Refusal.Code != "PROCESS_NOT_OWNED" || !strings.Contains(killForeign.Stderr, "PROCESS_NOT_OWNED") {
		t.Fatalf("expected PROCESS_NOT_OWNED for kill of foreign PID %s, got %+v", foreignPID, killForeign)
	}

	pkillForeignOut, err := f.call(t, t.Context(), `pkill -f "sleep 30"`)
	testutil.FailErr(t, "pkill foreign process", err)
	pkillForeign := decodeOutcome(t, pkillForeignOut)
	if pkillForeign.Refusal != nil || pkillForeign.Status != 1 || strings.Contains(pkillForeign.Stderr, foreignPID) {
		t.Fatalf("pkill matching only a foreign process must find nothing, got %+v", pkillForeign)
	}

	// pkill on a session-owned job succeeds.
	pkillOwnedOut, err := f.call(t, t.Context(), `external -- /bin/sleep 30 & pid=$!; pkill -f "sleep 30"; wait "$pid"; external -- /bin/echo "pkilled=$?"`)
	testutil.FailErr(t, "pkill owned process", err)
	pkillOwned := decodeOutcome(t, pkillOwnedOut)
	if pkillOwned.Refusal != nil || !strings.Contains(pkillOwned.Stdout, "pkilled=143") {
		t.Fatalf("expected pkill on owned process to settle with 143, got %+v", pkillOwned)
	}

	// A process a job started is the session's too: pkill signals that child
	// alone, by its kernel instance, and the job's shell carries on.
	childOut, err := f.call(t, t.Context(), `external -- /bin/sh -c '/bin/sleep 31; exit 0' & job=$!; i=0; until [ "$i" -ge 100 ]; do if pgrep -f -x '/bin/sleep 31'; then i=100; else i=$((i+1)); external -- /bin/sleep 0.1; fi; done; pkill -f -x '/bin/sleep 31'; external -- /bin/echo "pkill=$?"; wait "$job"; external -- /bin/echo "job=$?"`)
	testutil.FailErr(t, "pkill a job's child", err)
	child := decodeOutcome(t, childOut)
	// The job finishing 0 is its shell going on after its child's signal; a
	// signal to the job itself would settle it 143.
	if child.Refusal != nil || !strings.Contains(child.Stdout, "pkill=0") || !strings.Contains(child.Stdout, "job=0") {
		t.Fatalf("pkill of a job's child = %+v", child)
	}
}

func TestProgramPsCustomHeadersAndUnknownField(t *testing.T) {
	f := newProgramFixture(t)
	uid := strconv.Itoa(os.Getuid())
	for _, tc := range []struct{ args, header string }{
		{"-o 'pid=Process number' -o uid=Owner", "Process number Owner\n"},
		{"-o pid=Number -o uid=Owner", "Number Owner\n"},
		{"-o pid= -o uid=", ""},
	} {
		out, err := f.call(t, t.Context(), `external -- /bin/sleep 30 & p=$!; external -- /bin/echo "pid=$p"; ps -p "$p" `+tc.args+`; kill "$p"; wait "$p"`)
		testutil.FailErr(t, "custom ps output", err)
		got := decodeOutcome(t, out)
		pidLine, rest, _ := strings.Cut(got.Stdout, "\n")
		pid := strings.TrimPrefix(pidLine, "pid=")
		if want := tc.header + pid + " " + uid + "\n"; rest != want {
			t.Fatalf("ps %s: %+v; want %q after the pid line", tc.args, got, want)
		}
	}
	out, err := f.call(t, t.Context(), `external -- /bin/sleep 30 & p=$!; ps -p "$p" -o nonsense; s=$?; kill "$p"; wait "$p"; exit $s`)
	testutil.FailErr(t, "invalid ps field", err)
	got := decodeOutcome(t, out)
	if got.Status == 0 || got.Stdout != "" || got.Stderr != "ps: unknown output field: nonsense\n" {
		t.Fatalf("unknown field outcome: %+v", got)
	}
}

func extractLabeledSection(stdout, startMarker, endMarker string) (string, error) {
	lines := strings.Split(stdout, "\n")
	startIdx := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == startMarker {
			startIdx = i + 1
			break
		}
	}
	if startIdx < 0 {
		return "", fmt.Errorf("missing start marker %q", startMarker)
	}
	for i := startIdx; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == endMarker {
			return strings.Join(lines[startIdx:i], "\n"), nil
		}
	}
	return "", fmt.Errorf("missing end marker %q after %q", endMarker, startMarker)
}

func parseProcessListingPIDs(listing string, pidCol int, expectedHeader string) ([]string, error) {
	var pids []string
	headerChecked := expectedHeader == ""
	for _, rawLine := range strings.Split(listing, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) <= pidCol {
			return nil, fmt.Errorf("row %q has %d columns, want > %d", line, len(fields), pidCol)
		}
		if !headerChecked {
			if fields[0] != expectedHeader || fields[pidCol] != "PID" {
				return nil, fmt.Errorf("unexpected header %q (want %s ... PID at col %d)", line, expectedHeader, pidCol+1)
			}
			headerChecked = true
			continue
		}
		pids = append(pids, fields[pidCol])
	}
	if !headerChecked {
		return nil, fmt.Errorf("missing %s header in empty listing", expectedHeader)
	}
	return pids, nil
}

func TestParseProcessListingPIDs(t *testing.T) {
	const foreignPID = "71584"

	cases := []struct {
		name           string
		listing        string
		pidCol         int
		expectedHeader string
		wantPIDs       []string
		wantForeign    bool
	}{
		{
			name: "ps aux VSZ substring collision does not match foreign PID",
			listing: strings.Join([]string{
				"USER PID %CPU %MEM VSZ RSS TTY STAT START TIME COMMAND",
				"1000 71601 0.0 0.0 1971584 1280 - S 17:46 0:00 /bin/sleep 30 [session job #1 71601 running]",
				"1000 71640 0.0 0.0 1971584 1024 - S 17:46 0:00 /bin/sleep 30",
			}, "\n"),
			pidCol:         1,
			expectedHeader: "USER",
			wantPIDs:       []string{"71601", "71640"},
			wantForeign:    false,
		},
		{
			name: "ps aux detects foreign PID in PID column",
			listing: strings.Join([]string{
				"USER PID %CPU %MEM VSZ RSS TTY STAT START TIME COMMAND",
				"1000 71601 0.0 0.0 1971584 1280 - S 17:46 0:00 /bin/sleep 30 [session job #1 71601 running]",
				"1000 71584 0.0 0.0 123456 512 - S 17:46 0:00 /bin/sleep 30",
			}, "\n"),
			pidCol:         1,
			expectedHeader: "USER",
			wantPIDs:       []string{"71601", "71584"},
			wantForeign:    true,
		},
		{
			name: "ps -ef ignores foreign PID outside PID column",
			listing: strings.Join([]string{
				"UID PID PPID C STIME TTY TIME CMD",
				"1000 71601 71584 0.0 17:46 - 0:00 /bin/sleep 30 [session job #1 71601 running]",
			}, "\n"),
			pidCol:         1,
			expectedHeader: "UID",
			wantPIDs:       []string{"71601"},
			wantForeign:    false,
		},
		{
			name: "ps -ef detects foreign PID in PID column",
			listing: strings.Join([]string{
				"UID PID PPID C STIME TTY TIME CMD",
				"1000 71601 71500 0.0 17:46 - 0:00 /bin/sleep 30 [session job #1 71601 running]",
				"1000 71584 1 0.0 17:46 - 0:00 /bin/sleep 30",
			}, "\n"),
			pidCol:         1,
			expectedHeader: "UID",
			wantPIDs:       []string{"71601", "71584"},
			wantForeign:    true,
		},
		{
			name: "pgrep -a ignores foreign PID in command arguments",
			listing: strings.Join([]string{
				"71601 /bin/sleep 71584 [session job]",
				"71640 /bin/sleep 1971584",
			}, "\n"),
			pidCol:      0,
			wantPIDs:    []string{"71601", "71640"},
			wantForeign: false,
		},
		{
			name: "pgrep -a detects foreign PID in PID column",
			listing: strings.Join([]string{
				"71601 /bin/sleep 30 [session job]",
				"71584 /bin/sleep 30",
			}, "\n"),
			pidCol:      0,
			wantPIDs:    []string{"71601", "71584"},
			wantForeign: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseProcessListingPIDs(tc.listing, tc.pidCol, tc.expectedHeader)
			testutil.FailErr(t, "parse listing PIDs", err)
			if !slices.Equal(got, tc.wantPIDs) {
				t.Fatalf("parseProcessListingPIDs() = %v, want %v", got, tc.wantPIDs)
			}
			if gotForeign := slices.Contains(got, foreignPID); gotForeign != tc.wantForeign {
				t.Fatalf("foreign PID %s detected = %v, want %v (pids=%v)", foreignPID, gotForeign, tc.wantForeign, got)
			}
		})
	}
}
