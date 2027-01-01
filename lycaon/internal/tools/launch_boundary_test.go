package tools

import (
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
)

// A program starts within what a person has answered for: the reviewed
// boundary, less than it, or more by paths the person has granted.
func TestALaunchStaysWithinTheAnswers(t *testing.T) {
	answered := []pathgrant.Path{
		{Path: "/answered", Access: pathgrant.AccessRead, Tree: true},
		{Path: "/written", Access: pathgrant.AccessWrite, Tree: true},
		{Path: "/file", Access: pathgrant.AccessRead},
	}
	for name, tc := range map[string]struct {
		change func(*confine.Request)
		want   []hitl.LaunchChange
	}{
		"the same":                {change: func(*confine.Request) {}},
		"a folder taken back":     {change: func(r *confine.Request) { r.GrantedReadRoots = nil }},
		"the project read only":   {change: func(r *confine.Request) { r.ReadOnlyProject = true }},
		"one more hidden path":    {change: func(r *confine.Request) { r.ReadDenyPaths = append(r.ReadDenyPaths, "/more") }},
		"fewer ports":             {change: func(r *confine.Request) { r.LocalListenPorts = []uint16{80} }},
		"an answered folder":      {change: func(r *confine.Request) { r.GrantedReadRoots = append(r.GrantedReadRoots, "/answered") }},
		"an answered file":        {change: func(r *confine.Request) { r.GrantedReadFiles = []string{"/file"} }},
		"an answered write":       {change: func(r *confine.Request) { r.GrantedWriteRoots = []string{"/written"} }},
		"a folder for a file":     {func(r *confine.Request) { r.GrantedReadRoots = append(r.GrantedReadRoots, "/file") }, []hitl.LaunchChange{{Kind: hitl.LaunchReads, Path: "/file"}}},
		"a write where read":      {func(r *confine.Request) { r.GrantedWriteRoots = []string{"/answered"} }, []hitl.LaunchChange{{Kind: hitl.LaunchWrites, Path: "/answered"}}},
		"an unanswered folder":    {func(r *confine.Request) { r.GrantedReadRoots = append(r.GrantedReadRoots, "/other") }, []hitl.LaunchChange{{Kind: hitl.LaunchReads, Path: "/other"}}},
		"another project folder":  {func(r *confine.Request) { r.Roots = append(r.Roots, "/answered/b") }, []hitl.LaunchChange{{Kind: hitl.LaunchReaches, Path: "/answered/b"}}},
		"a hidden path shown":     {func(r *confine.Request) { r.ReadDenyPaths = nil }, []hitl.LaunchChange{{Kind: hitl.LaunchReads, Path: "/hidden"}}},
		"other ports":             {func(r *confine.Request) { r.LocalListenPorts = []uint16{443} }, []hitl.LaunchChange{{Kind: hitl.LaunchNetwork}}},
		"every port":              {func(r *confine.Request) { r.LocalListenPorts = nil }, []hitl.LaunchChange{{Kind: hitl.LaunchNetwork}}},
		"a direct connection":     {func(r *confine.Request) { r.Egress = confine.EgressDirectIP }, []hitl.LaunchChange{{Kind: hitl.LaunchNetwork}}},
		"another scratch folder":  {func(r *confine.Request) { r.SessionScratchRoot = "/scratch-b" }, []hitl.LaunchChange{{Kind: hitl.LaunchOther}}},
		"a socket":                {func(r *confine.Request) { r.SocketGrants = []confine.SocketGrant{{ApprovedPath: "/s"}} }, []hitl.LaunchChange{{Kind: hitl.LaunchReaches, Path: "/s"}}},
		"no longer a read folder": {change: func(r *confine.Request) { r.ReadRoots = nil }},
	} {
		t.Run(name, func(t *testing.T) {
			request := func() confine.Request {
				return confine.Request{
					ProcessControl: true, Roots: []string{"/project"}, SessionScratchRoot: "/scratch", GrantedReadRoots: []string{"/before"},
					ReadRoots: []string{"/host"}, ReadDenyPaths: []string{"/hidden"}, LocalListen: true, LocalListenPorts: []uint16{80, 81},
				}
			}
			launch := request()
			tc.change(&launch)
			got := (&reviewedLaunch{boundary: request()}).exceeds(launch, answered)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("changes = %+v, want %+v", got, tc.want)
			}
		})
	}
	t.Run("writable again", func(t *testing.T) {
		reviewed := confine.Request{ProcessControl: true, ReadOnlyProject: true}
		got := (&reviewedLaunch{boundary: reviewed}).exceeds(confine.Request{ProcessControl: true}, answered)
		if !slices.Equal(got, []hitl.LaunchChange{{Kind: hitl.LaunchWritesProject}}) {
			t.Fatalf("changes = %+v", got)
		}
	})
}

// Steps that start together and reach the same new folder ask once. A step
// that reaches something else still asks for it, and a step within the answers
// does not wait for an open question.
func TestStepsThatStartTogetherAskOnceForTheSameChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		args := map[string]any{"argv": []string{"fixture"}}
		call := ToolContext{
			Identity:  InvocationIdentity{SessionID: "task", ToolCallID: "call"},
			Execution: InvocationExecution{ProcessControl: true}, Effects: InvocationEffects{CanonicalArgs: args},
		}
		reviewed := confine.Request{ProcessControl: true, Roots: []string{"/project"}}
		call.StampExecutionApproval(args, reviewed)
		wider := reviewed
		wider.GrantedReadRoots = []string{"/added"}
		widest := wider
		widest.GrantedReadRoots = []string{"/added", "/more"}
		var questions atomic.Int32
		answer := func(allowed confine.Request) func([]hitl.LaunchChange) (confine.Request, error) {
			return func([]hitl.LaunchChange) (confine.Request, error) {
				questions.Add(1)
				time.Sleep(time.Minute)
				return allowed, nil
			}
		}
		var steps sync.WaitGroup
		for range 8 {
			steps.Go(func() {
				if err := call.ReviewLaunch(t.Context(), wider, answer(wider)); err != nil {
					t.Error(err)
				}
			})
		}
		synctest.Wait()
		opened := time.Now()
		if err := call.ReviewLaunch(t.Context(), reviewed, answer(reviewed)); err != nil || !time.Now().Equal(opened) {
			t.Errorf("a step within the answers waited: %v", err)
		}
		steps.Wait()
		if got := questions.Load(); got != 1 {
			t.Fatalf("%d questions for one change, want 1", got)
		}
		if err := call.ReviewLaunch(t.Context(), widest, answer(widest)); err != nil || questions.Load() != 2 {
			t.Fatalf("a further change asked %d questions in all, want 2: %v", questions.Load(), err)
		}
	})
}
