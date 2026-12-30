package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestWorkerWritesFollowCommit(t *testing.T) {
	rule := invariantstest.Rule(t, forbiddencalls.Family, "worker-writes-follow-commit")
	files := map[string]string{
		"lycaon/internal/session/workerworkspace/write.go": `package workerworkspace
type TouchLedger struct{}
func (*TouchLedger) RecordTouch() {}
type Service struct{ Ledger TouchLedger }
func (s Service) AfterWorkerWrite() { s.Ledger.RecordTouch() }
`,
		"lycaon/internal/tools/native/write.go": `package native
import "github.com/lycaon/lycaon/internal/tools"
func observeCommittedWorkerWrite(c tools.WorkerWriteCoordinator) { c.AfterWorkerWrite() }
func beginWorkerEffect(c tools.WorkerWriteCoordinator) { c.BeginWorkerEffect() }
`,
		"lycaon/internal/tools/launch.go": `package tools
import "github.com/lycaon/lycaon/internal/exec"
type WorkerWriteCoordinator interface { AfterWorkerWrite(); BeginWorkerEffect() }
func AgentCommandLaunch(c WorkerWriteCoordinator) { exec.AgentLaunch(); c.BeginWorkerEffect() }
`,
		"lycaon/internal/exec/launch.go": "package exec\nfunc AgentLaunch() {}\n",
	}
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Passes, 0)
	files["lycaon/internal/tools/other/bypass.go"] = `package other
import "github.com/lycaon/lycaon/internal/session/workerworkspace"
import "github.com/lycaon/lycaon/internal/tools"
import "github.com/lycaon/lycaon/internal/exec"
type Service struct{}
func (Service) AfterWorkerWrite(l *workerworkspace.TouchLedger) { l.RecordTouch() }
func reserve(c tools.WorkerWriteCoordinator) { c.AfterWorkerWrite() }
func AgentCommandLaunch() { exec.AgentLaunch() }
func before(s workerworkspace.Service) { s.AfterWorkerWrite() }
`
	result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
	invariantstest.Expect(t, result, invariantstest.Violates, 4)
	const file = "internal/tools/other/bypass.go"
	invariantstest.ExpectSite(t, result.Violations, "lycaon/"+file, 7, 50, invariants.ID{Call: "check", Finding: "violation", Key: file + ":reserve"})
	invariantstest.ExpectSite(t, result.Violations, "lycaon/"+file, 8, 34, invariants.ID{Call: "check", Finding: "violation", Key: file + ":AgentCommandLaunch"})
	invariantstest.ExpectSite(t, result.Violations, "lycaon/"+file, 9, 44, invariants.ID{Call: "check", Finding: "violation", Key: file + ":before"})
}
