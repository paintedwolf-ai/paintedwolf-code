package native

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// runObjectiveChecker uses the existing program runtime and its source capture.
// A suite requires a terminal record for the declared Go package or package::test.
func (t *VerifyTool) runObjectiveChecker(ctx context.Context, tc tools.ToolContext, o progress.VerificationObjective, declared time.Time, args map[string]any, source string) (string, error) {
	if o.Artifact.Kind != progress.VerificationArtifactSourceTree || t.Programs == nil || t.ChildReceipt == nil || t.SingleChild == nil || t.MatchingChild == nil || tc.Effects.Out == nil {
		return "", fmt.Errorf("verification requires the declared source tree and checker")
	}
	program := maps.Clone(args)
	delete(program, "objective_id")
	if t.DeclaredCommand != nil {
		if err := rejectDeclaredCommandOverride(t.DeclaredCommand(tc.ActiveRootPath()), program); err != nil {
			return "", err
		}
	}
	tc.Execution.VerificationCheck = true
	raw, err := t.Programs.Run(ctx, "verify", program, tc)
	if err != nil {
		return raw, err
	}
	run := tc.Effects.Out.SourceRun
	if run == nil {
		return raw, nil
	} // A parked program has not produced a terminal check.
	if run.Verdict == api.SourceVerdictUnverifiable || run.SourceRevision != o.Artifact.Version || run.SourceRootDigest != o.Artifact.Identity || !run.IsCheck || run.UserIntentID != o.TurnID {
		return raw, nil
	}
	var outcome command.ProgramOutcome
	if err := json.Unmarshal([]byte(raw), &outcome); err != nil {
		return "", err
	}
	if outcome.ProgramID != run.ProgramID || outcome.ProgramID == "" {
		return raw, nil
	}
	if id, err := t.MatchingChild(ctx, o.SessionID, outcome.ProgramID, source, o.Predicate.Checker); err == nil {
		return t.publishCheckerVerification(ctx, tc, o, declared, outcome, source, id)
	}
	// The command still ran, but no scoped evidence can be attributed to the checker.
	return raw, nil
}

func (t *VerifyTool) publishCheckerVerification(ctx context.Context, tc tools.ToolContext, o progress.VerificationObjective, declared time.Time, outcome command.ProgramOutcome, source, id string) (string, error) {
	child, err := t.ChildReceipt(ctx, o.SessionID, o.TurnID, id)
	if err != nil {
		return "", err
	}
	if child.StartedAt.Before(declared) {
		return "", fmt.Errorf("execution predates objective")
	}
	obs := progress.VerificationObservation{ReceiptID: id, Objective: o, Selector: o.Predicate.Selector, Method: progress.VerificationMethodChildExit, Observed: strconv.Itoa(child.Status), Executed: true}
	if o.Predicate.Kind == progress.VerificationPredicateSuite {
		obs.Method = progress.VerificationMethodTestSuite
		single, scopeErr := t.SingleChild(ctx, o.SessionID, outcome.ProgramID)
		if scopeErr == nil && single == id && !outcome.Truncated && textfile.StringSHA256(source) == o.Predicate.Checker && goJSONChecker(source) {
			obs.Count, obs.Observed, obs.Skipped = goSuiteObservation(outcome.Stdout, o.Predicate.Selector)
		}
	}
	actual := o.Artifact
	actual.Version, actual.Identity = sourceledger.VerificationState(ctx, tc.Source.Observations, tools.HostWriteRoot(tc))
	return t.publishVerification(ctx, actual, obs)
}

// A final package pass alone also describes a package with no tests. Count
// only actual run/terminal pairs. Malformed or clipped streams cannot pass.
func goSuiteObservation(output, selector string) (int, string, bool) {
	pkg, test, _ := strings.Cut(selector, "::")
	running := map[string]bool{}
	finished := map[string]bool{}
	skipped := 0
	verdict := ""
	scanner := bufio.NewScanner(strings.NewReader(output))
	for scanner.Scan() {
		var event struct{ Action, Package, Test string }
		if json.Unmarshal(scanner.Bytes(), &event) != nil {
			return 0, "", false
		}
		if event.Package != pkg {
			continue
		}
		if event.Test == "" {
			if event.Action == "pass" || event.Action == "fail" {
				verdict = event.Action
			}
			continue
		}
		if test != "" && event.Test != test {
			continue
		}
		switch event.Action {
		case "run":
			running[event.Test] = true
		case "pass", "fail", "skip":
			if !running[event.Test] {
				return 0, "", false
			}
			delete(running, event.Test)
			if event.Action == "skip" {
				skipped++
			} else {
				finished[event.Test] = event.Action == "pass"
			}
		}
	}
	if scanner.Err() != nil || verdict == "" || len(running) != 0 {
		return 0, "", false
	}
	if test != "" && len(finished) > 0 {
		verdict = "pass"
		if !finished[test] {
			verdict = "fail"
		}
	}
	for _, passed := range finished {
		if !passed {
			verdict = "fail"
		}
	}
	return len(finished), verdict, len(finished) == 0 && skipped > 0
}

// goJSONChecker recognizes a literal Go test invocation. A saved or piped
// stream cannot attest that a test runner executed against this version.
func goJSONChecker(source string) bool {
	env, cmd, args, err := argv.SplitCommandLine(source)
	if err != nil || len(env) != 0 {
		return false
	}
	if cmd == "external" && len(args) > 1 && args[0] == "--" {
		cmd, args = args[1], args[2:]
	}
	if filepath.Base(cmd) != "go" || len(args) < 2 || args[0] != "test" {
		return false
	}
	for _, arg := range args[1:] {
		if arg == "-exec" || strings.HasPrefix(arg, "-exec=") || arg == "-args" {
			return false
		}
	}
	return slices.Contains(args[1:], "-json")
}
