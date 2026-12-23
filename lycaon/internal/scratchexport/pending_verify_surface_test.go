package scratchexport

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
)

type surfaceCtxKey struct{}

type stubVerifyOriginLookup struct {
	argsDigest string
	err        error
}

func (s stubVerifyOriginLookup) VerifyReceiptOrigin(_ context.Context, _, _ string) (string, string, bool, error) {
	return "verify", s.argsDigest, s.err == nil, s.err
}

// A finished check whose save cannot be looked up says so as a fault of the
// host, never as a missing permission. Once the lookup works, it is saved.
func TestPendingSaveSurvivesALookupThatFails(t *testing.T) {
	ctx := t.Context()
	unread := errors.New("database unavailable")
	for name, broken := range map[string]func(*PendingVerifyCoordinator){
		"folders": func(c *PendingVerifyCoordinator) {
			c.SessionDirs = func(context.Context, string) (string, string, bool, error) { return "", "", false, unread }
		},
		"receipt": func(c *PendingVerifyCoordinator) { c.OriginLookup = stubVerifyOriginLookup{err: unread} },
		"permission": func(c *PendingVerifyCoordinator) {
			c.AuthorizeWrite = func(context.Context, string, scratch.Destination) error { return unread }
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newExportFixture(t)
			coord := PendingVerifyCoordinator{
				Service:        &Service{Publisher: f.publisher(4096)},
				OriginLookup:   stubVerifyOriginLookup{argsDigest: "digest"},
				SessionDirs:    func(context.Context, string) (string, string, bool, error) { return f.at.scratch, f.at.meta, true, nil },
				AuthorizeWrite: func(context.Context, string, scratch.Destination) error { return nil },
			}
			testutil.FailErr(t, "bind the save", coord.PersistPending(ctx, PersistPendingRequest{
				SessionID: testSession, InvocationID: "inv", ProgramID: "prog", DestRel: "check.json", ScratchDir: f.at.scratch, MetaDir: f.at.meta,
			}))
			settle := func(c PendingVerifyCoordinator) (reply struct {
				Verdict string         `json:"verdict"`
				Saved   *SavedSummary  `json:"saved"`
				Error   *exportFailure `json:"export_error"`
			}) {
				raw := c.SettleByProgramID(ctx, testSession, "prog", "inv", SettledCheck{Raw: `{"verdict":"pass"}`})
				testutil.FailErr(t, "decode reply", json.Unmarshal([]byte(raw), &reply))
				return reply
			}
			faulty := coord
			broken(&faulty)
			if got := settle(faulty); got.Verdict != "pass" || got.Error == nil || got.Error.Code != ErrorCode(ErrAuthorityUnavailable).String() {
				t.Fatalf("reply while the lookup fails: %+v", got)
			}
			if _, found := f.outcome("inv"); found {
				t.Fatal("a failed lookup was recorded as the outcome")
			}
			if got := settle(coord); got.Saved == nil || got.Error != nil {
				t.Fatalf("reply once the lookup works: %+v", got)
			}
		})
	}
}

func TestPendingVerifyResumedSurfaceBinding(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	withSurface := func(c context.Context, surfaceID string) context.Context {
		return context.WithValue(c, surfaceCtxKey{}, surfaceID)
	}
	surfaceFrom := func(c context.Context) string {
		v, _ := c.Value(surfaceCtxKey{}).(string)
		return v
	}

	newCoord := func(t *testing.T, allowFn func(ctx context.Context, sessionID string) error) (PendingVerifyCoordinator, string, string) {
		t.Helper()
		scratchDir := t.TempDir()
		metaDir := t.TempDir()
		svc := NewService(NewSessionQuota(1<<20), FileOutcomes{MetaRoot: func(context.Context, string) (string, error) { return metaDir, nil }})
		coord := PendingVerifyCoordinator{
			Service:      svc,
			OriginLookup: stubVerifyOriginLookup{argsDigest: "digest-verify-1"},
			SessionDirs: func(context.Context, string) (string, string, bool, error) {
				return scratchDir, metaDir, true, nil
			},
			AuthorizeWrite: func(authCtx context.Context, sessionID string, _ scratch.Destination) error {
				return allowFn(authCtx, sessionID)
			},
			WithSurface: withSurface,
		}
		return coord, scratchDir, metaDir
	}

	t.Run("coordinator bound writable surface succeeds on resume", func(t *testing.T) {
		t.Parallel()
		coord, scratchDir, metaDir := newCoord(t, func(authCtx context.Context, _ string) error {
			if surfaceFrom(authCtx) != "implement_investigate" {
				return ErrWriteNotAuthorized
			}
			return nil
		})
		if err := coord.PersistPending(ctx, PersistPendingRequest{
			SessionID: "sess-coord", InvocationID: "inv-1", ProgramID: "prog-1",
			DestRel: "coord_resumed.json", ScratchDir: scratchDir, MetaDir: metaDir,
			SurfaceID: "implement_investigate",
		}); err != nil {
			t.Fatalf("PersistPending: %v", err)
		}
		out := coord.SettleByProgramID(ctx, "sess-coord", "prog-1", "inv-1", SettledCheck{Raw: `{"verdict":"pass"}`})
		var env map[string]any
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatalf("unmarshal settled output: %v", err)
		}
		if saved, _ := env["saved"].(map[string]any); saved == nil || saved["path"] != "$scratch/coord_resumed.json" {
			t.Fatalf("expected saved receipt on valid coordinator resume, got %s", out)
		}
		if _, err := os.Stat(filepath.Join(scratchDir, "coord_resumed.json")); err != nil {
			t.Fatalf("expected published file: %v", err)
		}
	})

	t.Run("worker empty surface succeeds without inheriting ambient coordinator surface", func(t *testing.T) {
		t.Parallel()
		coord, scratchDir, metaDir := newCoord(t, func(authCtx context.Context, _ string) error {
			if surfaceFrom(authCtx) != "" {
				return ErrWriteNotAuthorized
			}
			return nil
		})
		if err := coord.PersistPending(ctx, PersistPendingRequest{
			SessionID: "sess-worker", InvocationID: "inv-w1", ProgramID: "prog-w1",
			DestRel: "worker_resumed.json", ScratchDir: scratchDir, MetaDir: metaDir,
		}); err != nil {
			t.Fatalf("PersistPending: %v", err)
		}
		// The caller's own surface must not reach the worker's permission check.
		ambientCtx := withSurface(ctx, "implement_investigate")
		out := coord.SettleByProgramID(ambientCtx, "sess-worker", "prog-w1", "inv-w1", SettledCheck{Raw: `{"verdict":"pass"}`})
		var env map[string]any
		if err := json.Unmarshal([]byte(out), &env); err != nil {
			t.Fatalf("unmarshal settled output: %v", err)
		}
		if saved, _ := env["saved"].(map[string]any); saved == nil || saved["path"] != "$scratch/worker_resumed.json" {
			t.Fatalf("expected saved receipt on valid worker resume, got %s", out)
		}
	})

	t.Run("tampered or stripped surface rejects with zero publication", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			tamperTo    string
			initialSurf string
		}{
			{name: "altered surface", initialSurf: "implement_routing", tamperTo: "implement_investigate"},
			{name: "stripped surface", initialSurf: "implement_routing", tamperTo: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				coord, scratchDir, metaDir := newCoord(t, func(authCtx context.Context, _ string) error {
					if surfaceFrom(authCtx) == "implement_investigate" {
						return nil
					}
					return ErrWriteNotAuthorized
				})
				if err := coord.PersistPending(ctx, PersistPendingRequest{
					SessionID: "sess-coord", InvocationID: "inv-t1", ProgramID: "prog-t1",
					DestRel: "tampered.json", ScratchDir: scratchDir, MetaDir: metaDir,
					SurfaceID: tc.initialSurf,
				}); err != nil {
					t.Fatalf("PersistPending: %v", err)
				}
				rec, found, err := LoadPendingVerifyBinding(metaDir, "prog-t1")
				if err != nil || !found {
					t.Fatalf("LoadPendingVerifyBinding: found=%t err=%v", found, err)
				}
				rec.SurfaceID = tc.tamperTo
				if err := SavePendingVerifyBinding(metaDir, rec); err != nil {
					t.Fatalf("SavePendingVerifyBinding tamper: %v", err)
				}
				out := coord.SettleByProgramID(withSurface(ctx, "implement_investigate"), "sess-coord", "prog-t1", "inv-t1", SettledCheck{Raw: `{"verdict":"pass"}`})
				var env map[string]any
				if err := json.Unmarshal([]byte(out), &env); err != nil {
					t.Fatalf("unmarshal settled output: %v", err)
				}
				if env["export_error"] == nil || env["saved"] != nil {
					t.Fatalf("expected export_error without saved receipt, got %s", out)
				}
				if _, statErr := os.Stat(filepath.Join(scratchDir, "tampered.json")); !errors.Is(statErr, fs.ErrNotExist) {
					t.Fatalf("tampered surface must not publish file, stat err = %v", statErr)
				}
			})
		}
	})
}
