package survey

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/tools"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
)

const moduleLimit = 64 << 10

type moduleRequest struct {
	blocked bool
	result  graph.GoRequirements
	item    *databaseCapture
	release func()
}

func (m *moduleRequest) close(h *heldText) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if m.item != nil {
		m.item.drop()
	}
	m.forget()
	*m = moduleRequest{}
}

// forget drops the parsed manifest, which its pinned text can make again.
func (m *moduleRequest) forget() bool {
	held := m.release != nil
	if held {
		m.release()
	}
	m.release, m.result = nil, graph.GoRequirements{}
	return held
}

func (m *moduleRequest) capture(ctx context.Context, v *DatabaseView, draft tools.EditorDocumentState) {
	if m.blocked || draft.DraftBytes > moduleLimit || m.item != nil {
		m.blocked = true
		return
	}
	item, err := v.captureHeld(ctx, "go.mod")
	if err != nil {
		return
	}
	if item.oversized || item.file.Size > moduleLimit {
		v.heldText().drop(map[string]*databaseCapture{"go.mod": item})
		return
	}
	m.item = item
}

// Capture the root manifest with admitted Go input. Parse only for explicit
// demand so statement order cannot alter the selected module generation.
func (v *DatabaseView) GoRequirements(ctx context.Context) (graph.GoRequirements, error) {
	var none graph.GoRequirements
	m := &v.module
	if !v.loaded || v.indexErr != nil || v.Memory == nil || m.blocked || m.item == nil {
		return none, ctx.Err()
	}
	text, _, err := v.load(ctx, m.item)
	if errors.Is(err, graph.ErrLimit) {
		return none, ctx.Err()
	}
	if err != nil {
		return none, err
	}
	h := v.heldText()
	h.mu.Lock()
	defer h.mu.Unlock()
	if m.release != nil {
		return m.result, ctx.Err()
	}
	err = h.room(func() (err error) {
		m.release, err = v.Memory.ReserveProgramState(ctx, 64<<10+int64(len(text))*48)
		return err
	})
	if err != nil {
		return none, ctx.Err()
	}
	m.result = moduleRequirements(text, m.item.file.Digest)
	return m.result, ctx.Err()
}

func moduleRequirements(text, digest string) graph.GoRequirements {
	var none graph.GoRequirements
	f, err := modfile.Parse("go.mod", []byte(text), func(name, version string) (string, error) {
		if module.Check(name, version) != nil || module.CanonicalVersion(version) != version {
			return "", graph.ErrSyntax
		}
		return version, nil
	})
	if err != nil || f.Module == nil || module.CheckPath(f.Module.Mod.Path) != nil || len(f.Replace)+len(f.Exclude)+len(f.Tool)+len(f.Retract)+len(f.Ignore) != 0 {
		return none
	}
	result := graph.GoRequirements{Digest: digest, Direct: map[string]graph.GoRequirement{}}
	seen := map[string]bool{}
	for _, r := range f.Require {
		if seen[r.Mod.Path] || r.Mod.Path == f.Module.Mod.Path {
			return none
		}
		seen[r.Mod.Path] = true
		if !r.Indirect {
			result.Direct[r.Mod.Path] = graph.GoRequirement{Version: r.Mod.Version, Line: r.Syntax.Start.Line}
		}
	}
	return result
}
