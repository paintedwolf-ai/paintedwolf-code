package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestProjectWritingRoutesHoldTheProject(t *testing.T) {
	t.Parallel()
	rule := invariantstest.Rule(t, forbiddencalls.Family, "project-writing-routes-hold-the-project")
	for _, tc := range []struct {
		name, route string
		want        invariantstest.Outcome
	}{
		{"project write wrapped with holdProject", `s.registerV1Operation(nil, opWriteProject, s.holdProject(writeProject))`, invariantstest.Passes},
		{"session write wrapped with holdChatProject", `s.registerV1Operation(nil, opWriteSession, s.holdChatProject(writeProject))`, invariantstest.Passes},
		{"project write holding inside handler", `s.registerV1Operation(nil, opWriteProject, writeProjectHolding)`, invariantstest.Passes},
		{"read-only project route", `s.registerV1Operation(nil, opReadProject, readProject)`, invariantstest.Passes},
		{"non-project route writing device file", `s.registerV1Operation(nil, opWriteDevice, writeProject)`, invariantstest.Passes},
		{"project write without hold", `s.registerV1Operation(nil, opWriteProject, writeProject)`, invariantstest.Violates},
		{"session git change without hold", `s.registerV1Operation(nil, opWriteSession, changeGit)`, invariantstest.Violates},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			result := invariants.Evaluate(invariantstest.Fixture(t, map[string]string{
				"lycaon/internal/fseffect/replace.go": `package fseffect
func Replace() {}
`,
				"lycaon/internal/gitexec/change.go": `package gitexec
func Change() {}
`,
				"lycaon/internal/api/requestscope/scope.go": `package requestscope
func BeginRuntime() {}
`,
				"lycaon/internal/api/routes.go": `package api

import (
	"github.com/lycaon/lycaon/internal/api/requestscope"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/gitexec"
)

type generatedOperation struct { Path string }

var (
	opWriteProject = generatedOperation{Path: "/v1/projects/{id}/blueprints/{blueprint_id}/launch"}
	opWriteSession = generatedOperation{Path: "/v1/sessions/{id}/rewind"}
	opReadProject  = generatedOperation{Path: "/v1/projects/{id}/blueprints"}
	opWriteDevice  = generatedOperation{Path: "/v1/settings/limits"}
)

type Server struct{}
func (s *Server) registerV1Operation(_ any, _ generatedOperation, _ func()) {}
func (s *Server) holdProject(next func()) func() { return next }
func (s *Server) holdChatProject(next func()) func() { return next }

func writeProject() { fseffect.Replace() }
func writeProjectHolding() { requestscope.BeginRuntime(); fseffect.Replace() }
func changeGit() { gitexec.Change() }
func readProject() {}

func (s *Server) setupRoutes() {
	s.registerV1Operation(nil, opReadProject, readProject)
	` + tc.route + `
}
`,
			}), rule)
			invariantstest.Expect(t, result, tc.want, 0)
		})
	}
}
