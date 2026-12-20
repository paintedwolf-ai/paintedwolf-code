package portablepython

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

func init() {
	hardening.RegisterRoute(hardening.Route{
		ID:   hardening.RoutePython,
		Open: openPythonHardeningConnection,
	})
}

type pythonHardeningRegistry struct {
	inv workspace.Inventory
}

func (r pythonHardeningRegistry) WithInventory(_ context.Context, fn func(workspace.Inventory) error) error {
	return fn(r.inv)
}

type pythonHardeningSource struct{}

func (pythonHardeningSource) Load(context.Context, []string) (relation.Snapshot, error) {
	return relation.Snapshot{ID: "hardening", Tables: map[string][][]any{"snapshot": {{int64(1), "hardening", "visible"}}}}, nil
}

func (pythonHardeningSource) Close() error { return nil }

func (pythonHardeningSource) Reserve(_ context.Context, _ string, _ int64) (func(), error) {
	return func() {}, nil
}

func (pythonHardeningSource) Admit(context.Context, pythonruntime.ReachedOperation) (pythonruntime.OperationDecision, error) {
	return pythonruntime.OperationDecision{}, nil
}

func (pythonHardeningSource) RecordOutcome(context.Context, string, pythonruntime.OperationOutcome) {}

// openPythonHardeningConnection opens a real staged Python workspace session
// connection and exposes its managed SQLite connection for F1/F2 checks.
func openPythonHardeningConnection(ctx context.Context) (*hardening.LiveConnection, error) {
	baseDir, err := os.MkdirTemp("", "pw-python-hardening-*")
	if err != nil {
		return nil, err
	}
	privateDir := filepath.Join(baseDir, "private")
	mountDir := filepath.Join(baseDir, "mount")
	var dir *workspace.Directory
	var sess *workspaceSession
	cleanup := func() error {
		var errs []error
		if sess != nil {
			errs = append(errs, sess.closeConnections())
			_, _, stageErr := sess.settleAll(context.WithoutCancel(ctx), false, nil)
			errs = append(errs, stageErr)
			sess.cancel()
		}
		if dir != nil {
			errs = append(errs, dir.Close())
		}
		errs = append(errs, os.RemoveAll(baseDir))
		return errors.Join(errs...)
	}
	ok := false
	defer func() {
		if !ok {
			_ = cleanup()
		}
	}()
	if err := errors.Join(os.Mkdir(privateDir, 0o700), os.Mkdir(mountDir, 0o700)); err != nil {
		return nil, err
	}
	reg := pythonHardeningRegistry{inv: workspace.Inventory{
		Scope: workspace.Scope{Project: "hardening", Session: "python", Actor: "coordinator"},
		Roots: []workspace.Root{{ID: "root-A", Label: "src", Authority: "v1", Visible: true}},
	}}
	dir = workspace.NewDirectory(privateDir, nil)
	frame, err := dir.Capture(ctx, reg, reg.inv.Scope)
	if err != nil {
		return nil, err
	}
	broker, err := frame.StoredBroker(mountDir, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return pythonHardeningSource{}, pythonHardeningSource{}, nil
	})
	if err != nil {
		return nil, err
	}
	entry := frame.Entries()[0]
	operand := filepath.Join(mountDir, entry.Name)
	sess = newWorkspaceSession(ctx, Databases{
		Namespace: frame.Namespace(),
		Order:     []string{entry.Name},
		Roots:     map[string]string{entry.Name: operand},
		Writable:  map[string]bool{entry.Name: true},
		Broker:    broker,
		Budget:    pythonHardeningSource{},
		Validate: func(vctx context.Context) error {
			return frame.Guard(vctx, []string{entry.Key}, func() error { return nil })
		},
	}, pythonruntime.NewStopLatch(nil), pythonHardeningSource{})
	if sess == nil {
		return nil, errors.New("python hardening workspace session unavailable")
	}
	reply, _, err := sess.handle(workspaceRequestFrame{Action: "connect", Root: "$" + frame.Namespace() + "/" + entry.Name})
	if err != nil {
		return nil, err
	}
	live := sess.connections[reply.Connection].reader.LiveConnection(hardening.RoutePython)
	ok = true
	return &hardening.LiveConnection{
		Route:   hardening.RoutePython,
		RawConn: live.RawConn,
		Eval:    live.Eval,
		Close:   cleanup,
	}, nil
}
