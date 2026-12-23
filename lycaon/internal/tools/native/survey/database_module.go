package survey

import (
	"context"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/tools"
	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
)

const moduleLimit = 64 << 10

type moduleRequest struct {
	blocked bool
	result  graph.GoRequirements
	item    databaseCapture
	release func()
}

func (m *moduleRequest) close() {
	if m.item.close != nil {
		m.item.close()
	}
	if m.release != nil {
		m.release()
	}
	*m = moduleRequest{}
}

func (m *moduleRequest) capture(ctx context.Context, v *DatabaseView, draft tools.EditorDocumentState) {
	if m.blocked || draft.DraftBytes > moduleLimit || m.item.close != nil {
		m.blocked = true
		return
	}
	item, err := v.capture(ctx, "go.mod", draft)
	if err != nil {
		return
	}
	if item.oversized || len(item.text) > moduleLimit {
		if item.close != nil {
			item.close()
		}
		return
	}
	m.item = item
}

// Capture the root manifest with admitted Go input. Parse only for explicit
// demand so statement order cannot alter the selected module generation.
func (v *DatabaseView) GoRequirements(ctx context.Context) (graph.GoRequirements, error) {
	var none graph.GoRequirements
	if !v.loaded || v.indexErr != nil || v.Memory == nil {
		return none, ctx.Err()
	}
	m := &v.module
	if m.release != nil {
		return m.result, ctx.Err()
	}
	if m.blocked || m.item.close == nil || len(m.item.text) > moduleLimit {
		return none, ctx.Err()
	}
	free, err := v.Memory.ReserveProgramState(ctx, 64<<10+int64(len(m.item.text))*48)
	if err != nil {
		return none, ctx.Err()
	}
	m.release = free
	m.result = moduleRequirements(m.item)
	return m.result, ctx.Err()
}

func moduleRequirements(item databaseCapture) graph.GoRequirements {
	var none graph.GoRequirements
	f, err := modfile.Parse("go.mod", []byte(item.text), func(name, version string) (string, error) {
		if module.Check(name, version) != nil || module.CanonicalVersion(version) != version {
			return "", graph.ErrSyntax
		}
		return version, nil
	})
	if err != nil || f.Module == nil || module.CheckPath(f.Module.Mod.Path) != nil || len(f.Replace)+len(f.Exclude)+len(f.Tool)+len(f.Retract)+len(f.Ignore) != 0 {
		return none
	}
	result := graph.GoRequirements{Digest: item.file.Digest, Direct: map[string]graph.GoRequirement{}}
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
