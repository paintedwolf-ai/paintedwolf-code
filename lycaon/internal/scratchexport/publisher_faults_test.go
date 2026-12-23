package scratchexport

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	faultDest    = "fault.txt"
	faultPayload = "fault-class-payload\n"
	hostSentinel = "private-host-root-sentinel"
)

// exportStages are the durable steps an export passes, in order. The rename
// lies between the third and the fourth.
var exportStages = []string{"after_stage_replace", "after_stage", "after_ready_intent", "after_rename", "after_published_intent"}

type exportFault struct {
	name string
	// crash stops the host at a stage; the export is finished by recovery.
	crash string
	// arrange breaks one step and returns the context the export runs under.
	arrange func(t *testing.T, pub *Publisher, req *ServiceRequest) context.Context
	saves   bool
}

func exportFaults() []exportFault {
	var faults []exportFault
	for i, stage := range exportStages {
		faults = append(faults,
			exportFault{name: "caller stops " + stage, saves: i >= 3, arrange: func(t *testing.T, pub *Publisher, _ *ServiceRequest) context.Context {
				ctx, cancel := context.WithCancel(t.Context())
				t.Cleanup(cancel)
				pub.reached = func(at string) {
					if at == stage {
						cancel()
					}
				}
				return ctx
			}},
			// A result that was ready is finished; an earlier one is not.
			exportFault{name: "host stops " + stage, crash: stage, saves: i >= 2},
		)
	}
	return append(faults,
		exportFault{name: "caller stops while the result is framed", arrange: func(t *testing.T, _ *Publisher, req *ServiceRequest) context.Context {
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			frame := req.Frame
			req.Frame = func(limit int64) (FramedPayload, error) {
				cancel()
				return frame(limit)
			}
			return ctx
		}},
		exportFault{name: "disk is full", arrange: func(t *testing.T, pub *Publisher, _ *ServiceRequest) context.Context {
			pub.stageReplace = func(req fseffect.ReplaceRequest) (fseffect.Result, error) {
				return fseffect.Result{}, &os.PathError{Op: "write", Path: filepath.Join(req.Root, hostSentinel, req.Rel), Err: syscall.ENOSPC}
			}
			return t.Context()
		}},
		exportFault{name: "folder is not flushed after the rename", saves: true, arrange: func(t *testing.T, pub *Publisher, _ *ServiceRequest) context.Context {
			pub.relocateDest = func(from, to fseffect.Location, expected string) error {
				if err := fseffect.RelocateGuardedExistingParent(from, to, expected); err != nil {
					return err
				}
				return &os.PathError{Op: "sync", Path: filepath.Join(to.Root, hostSentinel), Err: syscall.EIO}
			}
			return t.Context()
		}},
		exportFault{name: "permission ends while the result is staged", arrange: func(t *testing.T, _ *Publisher, req *ServiceRequest) context.Context {
			asked := 0
			req.AuthorizeWrite = func(ctx context.Context, dest scratch.Destination) error {
				if asked++; asked > 1 {
					return denyWrite(ctx, dest)
				}
				return nil
			}
			return t.Context()
		}},
	)
}

// Whatever stops an export, and whether or not its outcome can be recorded at
// that moment, the reply, the recorded outcome and a repeated call all say
// what is on disk; the producer runs once; no staged file, intent or used-up
// room is left behind; and no failure names a host path.
func TestExportOutcomeIsWhatIsOnDisk(t *testing.T) {
	const limit = 1024
	for _, fault := range exportFaults() {
		for _, recorderDown := range []bool{false, true} {
			name := fault.name
			if recorderDown {
				name += " with the outcome store down"
			}
			t.Run(name, func(t *testing.T) {
				f := newExportFixture(t)
				f.outcomes.fail.Store(recorderDown)
				pub, req := f.publisher(limit), f.request("inv-fault", faultDest, faultPayload)
				noHostPath := func(err error) {
					t.Helper()
					shown := AttachExportFailure(`{"ok":true}`, faultDest, err)
					for _, private := range []string{f.at.scratch, f.at.meta, hostSentinel} {
						if strings.Contains(shown, private) {
							t.Fatalf("failure names a host path: %s", shown)
						}
					}
				}
				if fault.crash != "" {
					f.publishUntilCrash(pub, req, fault.crash)
				} else {
					ctx := t.Context()
					if fault.arrange != nil {
						ctx = fault.arrange(t, pub, &req)
					}
					_, err := pub.Publish(ctx, req)
					if content, there := f.saved(faultDest); (err == nil) != there || there != fault.saves || there && content != faultPayload {
						t.Fatalf("export returned %v, file there=%t %q, want saved=%t", err, there, content, fault.saves)
					}
					if err != nil {
						noHostPath(err)
					}
				}

				f.outcomes.fail.Store(false)
				restarted := f.publisher(limit)
				f.recoverSession(restarted, allowRecovery)
				recorded, found := f.outcome(req.InvocationID)
				if _, there := f.saved(faultDest); !found || recorded.Succeeded != there || there != fault.saves {
					t.Fatalf("recorded found=%t %+v, file there=%t, want saved=%t", found, recorded, there, fault.saves)
				}
				if staged, intents := f.staged(), f.intents(); len(staged) != 0 || len(intents) != 0 {
					t.Fatalf("left behind staged=%v intents=%v", staged, intents)
				}
				room, err := restarted.Quota.Available(t.Context(), f.at.scratch)
				testutil.FailErr(t, "measure room", err)
				if used := limit - room; used != 0 && !fault.saves || fault.saves && used != int64(len(faultPayload)) {
					t.Fatalf("%d bytes are used", used)
				}

				f.recoverSession(restarted, allowRecovery)
				produced := f.produced.Load()
				_, replayErr := restarted.Publish(t.Context(), req)
				if (replayErr == nil) != fault.saves || f.produced.Load() != produced {
					t.Fatalf("repeated call: err=%v, producer ran %d more times", replayErr, f.produced.Load()-produced)
				}
				if replayErr != nil {
					noHostPath(replayErr)
				}
				if again, _ := f.outcome(req.InvocationID); !reflect.DeepEqual(again, recorded) {
					t.Fatalf("outcome changed from %+v to %+v", recorded, again)
				}
			})
		}
	}
}

// Leftover files at the staging path of a failed export are removed only when
// they are the export's own.
func TestFailedExportLeavesForeignStagedFile(t *testing.T) {
	for _, stage := range []string{"after_stage", "after_ready_intent"} {
		t.Run(stage, func(t *testing.T) {
			f := newExportFixture(t)
			pub := f.publisher(1024)
			f.publishUntilCrash(pub, f.request("inv", "out.txt", "original"), stage)
			staged := filepath.Join(stageSubdir, f.staged()[0])
			// The same bytes in another file are still another file.
			f.put("other", "original")
			testutil.FailErr(t, "replace the staged file", os.Rename(filepath.Join(f.at.scratch, "other"), filepath.Join(f.at.scratch, staged)))

			f.recoverSession(pub, allowRecovery)
			if content, there := f.saved(staged); !there || content != "original" {
				t.Fatalf("foreign staged file there=%t %q", there, content)
			}
			if outcome, found := f.outcome("inv"); !found || outcome.Succeeded {
				t.Fatalf("outcome found=%t %+v, want a failure", found, outcome)
			}
			if _, there := f.saved("out.txt"); there {
				t.Fatal("a file the export did not stage became visible")
			}
		})
	}
}
