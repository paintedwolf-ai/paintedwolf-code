package hoststate

import (
	"context"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/pongoplain"
)

type templateRecorderKey struct{}

func scopedTemplateRecorder(ctx context.Context) *pongoplain.BranchRecorder {
	recorder, _ := ctx.Value(templateRecorderKey{}).(*pongoplain.BranchRecorder)
	return recorder
}

// ForkTemplateRecording captures one render sequence with the current case
// label and without installing a process-wide recorder.
func (t *CoverageTracker) ForkTemplateRecording(ctx context.Context) (context.Context, *CoverageTracker) {
	fork := t.Fork()
	fork.currentCase.Store(t.currentCase.Load())
	return context.WithValue(ctx, templateRecorderKey{}, fork.templateRec), fork
}

// MergeTemplateRecording joins a completed fork in original render order.
// The fork belongs to this merge after all its renders have finished.
func (t *CoverageTracker) MergeTemplateRecording(fork *CoverageTracker) {
	dst, src := t.templateRec, fork.templateRec
	dst.Mu.Lock()
	defer dst.Mu.Unlock()
	if dst.Rendered == nil {
		dst.Rendered = make(map[string]int, len(src.Rendered))
	}
	for ref, count := range src.Rendered {
		dst.Rendered[ref] += count
	}
	for id, hit := range src.Hits {
		out := dst.Hits[id]
		if out == nil {
			dst.Hits[id] = hit
			continue
		}
		out.TakenTrue += hit.TakenTrue
		out.TakenFalse += hit.TakenFalse
	}
	if dst.Conditions == nil {
		dst.Conditions = maps.Clone(src.Conditions)
		return
	}
	for id, hit := range src.Conditions {
		out := dst.Conditions[id]
		if out == nil {
			dst.Conditions[id] = hit
			continue
		}
		for _, vector := range hit.Vectors {
			i := slices.IndexFunc(out.Vectors, func(previous *pongoplain.ConditionVector) bool {
				return previous.Decision == vector.Decision && previous.Partition == vector.Partition &&
					slices.Equal(previous.Atoms, vector.Atoms) && slices.Equal(previous.Path, vector.Path)
			})
			if i < 0 {
				out.Vectors = append(out.Vectors, vector)
			} else {
				out.Vectors[i].Count += vector.Count
			}
		}
	}
}
