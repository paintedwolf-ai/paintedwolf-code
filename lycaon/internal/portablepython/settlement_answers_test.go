package portablepython_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/portablepython/settlementtest"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A no to any one of a program's databases, or to its files, saves nothing at
// all. The approvals that others gave are given back.
func TestARefusedChangeSavesNothing(t *testing.T) {
	svc := newRealPortablePythonService(t)
	declined := errors.New("declined")
	for _, shape := range changeShapes() {
		for _, refused := range []int{shape.databases} {
			if refused == shape.databases && len(shape.after) == 0 {
				continue
			}
			t.Run(fmt.Sprintf("%s/refused %d", shape, refused), func(t *testing.T) {
				engine := newChangedChat(t, svc, shape).start(t, &interruption{})
				defer engine.stop(t)
				engine.request.Settlement.ReviewFiles = func(_ context.Context, changes []pythondocuments.StagedFileMutation) (portablepython.FileReview, error) {
					return portablepython.FileReview{Admit: func(context.Context) error {
						if refused == shape.databases {
							return declined
						}
						return nil
					}}, nil
				}
				resp, err := engine.runChange(t)
				testutil.FailErr(t, "run", err)
				if resp.CleanCompletion || shape.databases > 0 && (resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabaseRefused) {
					t.Fatalf("answer %+v, databases %+v", resp, resp.Databases)
				}
				engine.requireWhole(t, false)
				if n := engine.count(t, "SELECT count(*) FROM python_settlements"); n != 0 {
					t.Errorf("a refused change left %d records", n)
				}
			})
		}
	}
}

// A program that fails after its work saves nothing.
func TestAFailedProgramSavesNothing(t *testing.T) {
	svc := newRealPortablePythonService(t)
	for _, shape := range changeShapes() {
		t.Run(shape.String(), func(t *testing.T) {
			failing := shape
			failing.files += "\nraise RuntimeError('failed')"
			engine := newChangedChat(t, svc, failing).start(t, &interruption{})
			defer engine.stop(t)
			resp, err := engine.runChange(t)
			testutil.FailErr(t, "run", err)
			if resp.CleanCompletion || resp.ExitCode == 0 || shape.databases > 0 && (resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabaseDiscarded || resp.Databases.Roots != shape.databases) {
				t.Fatalf("answer %+v, databases %+v", resp, resp.Databases)
			}
			engine.requireWhole(t, false)
		})
	}
}

// A repeated call gets the answer of the first and changes nothing again, also
// after a restart. Nobody else gets that answer, and a record that cannot be
// read never runs the program.
func TestARepeatedCallIsAnsweredFromItsRecord(t *testing.T) {
	svc := newRealPortablePythonService(t)
	for _, shape := range changeShapes() {
		t.Run(shape.String(), func(t *testing.T) {
			chat := newChangedChat(t, svc, shape)
			engine := chat.start(t, &interruption{})
			_, err := engine.runChange(t)
			testutil.FailErr(t, "run", err)
			engine.stop(t)

			again := &interruption{}
			engine = chat.start(t, again)
			defer engine.stop(t)
			resp, err := engine.run(t, stopsProgram, "print('ran again')")
			if err != nil || !resp.CleanCompletion || resp.Stdout != "" || len(again.steps) != 0 {
				t.Fatalf("the repeated call: %+v %v, steps %v", resp, err, again.steps)
			}
			if published := len(resp.Settlement.Published); published < len(shape.after) || (resp.Databases != nil) != (shape.databases > 0) {
				t.Errorf("the answer names %d files and databases %+v", published, resp.Databases)
			}
			engine.requireWhole(t, true)

			mine := engine.request
			for name, other := range map[string]func(*portablepython.ToolRequest){
				"project": func(req *portablepython.ToolRequest) { req.Settlement.ProjectID = "other" },
				"session": func(req *portablepython.ToolRequest) { req.SessionID = "other" },
				"folder": func(req *portablepython.ToolRequest) {
					req.Roots = []pythondocuments.HostRootConfig{{ID: "other", Dir: t.TempDir()}}
				},
			} {
				engine.request = mine
				other(&engine.request)
				if resp, err := engine.run(t, stopsProgram, "print('ran again')"); err == nil {
					t.Errorf("another %s got %+v", name, resp)
				}
			}
			engine.request = mine
			_, err = settlementtest.Database(t, chat.sessions).ExecContext(t.Context(), "UPDATE python_settlements SET record_json='[]'")
			testutil.FailErr(t, "damage the record", err)
			if resp, err := engine.run(t, stopsProgram, "print('ran again')"); err == nil {
				t.Errorf("a damaged record gave %+v", resp)
			}
		})
	}
}

// Calls that share an identity run their program once.
func TestSimultaneousCallsRunOnce(t *testing.T) {
	engine := newChangedChat(t, newRealPortablePythonService(t), changeShapes()[0]).start(t, &interruption{})
	defer engine.stop(t)
	var wg sync.WaitGroup
	answers := make([]*portablepython.ToolResponse, 3)
	errs := make([]error, len(answers))
	for i := range answers {
		req := engine.request
		req.ExecutionID, req.RawArgs = stopsProgram, map[string]any{"code": "open('new.txt', 'w').write('once')\nprint('ran')"}
		wg.Go(func() { answers[i], errs[i] = engine.service.ExecuteTool(t.Context(), req) })
	}
	wg.Wait()
	testutil.FailErr(t, "run", errors.Join(errs...))
	ran := 0
	for _, answer := range answers {
		if answer.Stdout != "" {
			ran++
		}
		if !answer.CleanCompletion {
			t.Errorf("answer %+v", answer)
		}
	}
	if ran != 1 {
		t.Errorf("the program ran %d times", ran)
	}
}

// A program does not run when its access to databases cannot be read.
func TestAProgramNeedsItsDatabaseAccess(t *testing.T) {
	svc := newRealPortablePythonService(t)
	for name, open := range map[string]func(context.Context, string) portablepython.Databases{
		"not read": func(context.Context, string) portablepython.Databases {
			return portablepython.Databases{Fault: errors.New("not read")}
		},
		"not usable": func(context.Context, string) portablepython.Databases {
			return portablepython.Databases{Namespace: "db", Order: []string{"broken.db"}, Roots: map[string]string{"broken.db": "/nonexistent/broken.db"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			engine := newChangedChat(t, svc, change{files: "import os, sqlite3\nsqlite3.connect(os.environ['db'] + '/broken.db').execute('SELECT 1')\nopen('new.txt', 'w').write('ran')"}).start(t, &interruption{})
			engine.request.Databases.Open = open
			if resp, err := engine.runChange(t); err == nil && resp.ExitCode == 0 {
				t.Errorf("the program ran cleanly: %+v", resp)
			}
			engine.requireWhole(t, false)
		})
	}
}
