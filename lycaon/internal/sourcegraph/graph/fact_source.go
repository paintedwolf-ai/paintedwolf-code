package graph

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// storedRelations are the ones that stored facts answer. The other two of the
// list say nothing about files.
var storedRelations = []string{"calls", "unresolved_calls", "call_candidates", "definitions", "imports", "files", "snapshot", "capabilities"}

// storedAnswer is the last answer from stored facts. Its rows are charged to
// the source until another question replaces them.
type storedAnswer struct {
	tables string
	asked  relation.Question
	rows   rows
	within string
}

var _ relation.QuestionSource = (*Source)(nil)

func answeredByFacts(tables []string) bool {
	return !slices.ContainsFunc(tables, func(t string) bool { return !slices.Contains(storedRelations, t) }) &&
		slices.ContainsFunc(tables, func(t string) bool { return t != "snapshot" && t != "capabilities" })
}

// LoadQuestion answers from the stored facts of the files.
func (s *Source) LoadQuestion(ctx context.Context, tables []string, q relation.Question) (relation.Snapshot, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	view, ok := s.view.(FactView)
	if !ok || !answeredByFacts(tables) || strings.ContainsAny(q.Path+q.Prefix, "\\\x00") {
		return relation.Snapshot{}, false, nil
	}
	ctx, err := s.acquisition(ctx)
	if err != nil {
		return relation.Snapshot{}, false, err
	}
	key := strings.Join(tables, "/")
	if s.answer.tables == key && s.answer.asked == q {
		return s.snapshot(s.answer.rows, true, false), true, nil
	}
	s.dropSubset()
	s.dropLive()
	s.dropInventory()
	ok, err = view.ReadFacts(ctx, q, func(files []File, partial bool, facts *filefacts.Reader) error {
		s.dropLive()
		s.answer = storedAnswer{tables: key, asked: q, rows: rows{}}
		return s.answerFrom(ctx, tables, files, partial, facts)
	})
	if err == nil && ok {
		err = s.valid(ctx)
	}
	if err != nil || !ok {
		s.dropLive()
		return relation.Snapshot{}, false, err
	}
	return s.snapshot(s.answer.rows, true, false), true, nil
}

func (s *Source) answerFrom(ctx context.Context, tables []string, files []File, partial bool, facts *filefacts.Reader) error {
	if err := s.chargeListing(ctx, &s.liveReleases, files); err != nil {
		return err
	}
	digest, err := digestOf(ctx, files, partial)
	if err != nil {
		return err
	}
	s.inventoryDigest = digest
	var visible func(File) bool
	if v, ok := s.view.(PathVisibility); ok {
		visible = v.PathVisible
	}
	stored, err := NewStored(ctx, facts, s.id, s.version, files, partial, visible)
	if err != nil {
		return err
	}
	out := s.answer.rows
	for _, table := range tables {
		out[table] = nil
	}
	out["snapshot"] = nil
	out.add("snapshot", int64(relation.SchemaVersion), s.id.SnapshotID, s.id.Label)
	if slices.Contains(tables, "capabilities") {
		capabilities(out)
	}
	asked := slices.DeleteFunc(slices.Clone(tables), func(t string) bool { return t == "snapshot" || t == "capabilities" })
	err = stored.Answer(s.answer.asked, asked, func(part map[string][][]any) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.chargeTo(ctx, &s.liveReleases, rowBytes(part)); err != nil {
			return err
		}
		for table, found := range part {
			out[table] = append(out[table], found...)
		}
		s.callRowsBuilt += uint64(len(part["calls"]))
		return nil
	})
	s.answer.within = stored.narrower
	if errors.Is(err, ErrLimit) {
		return s.tooLarge()
	}
	return err
}

// TooLarge is the refusal for a caller that has no room for the last answer.
func (s *Source) TooLarge() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tooLarge()
}

func (s *Source) tooLarge() error {
	return &relation.TooLarge{Question: s.answer.asked, Within: s.answer.within}
}

// rowBytes is what the rows of an answer hold. Rows that stand for the same
// gap share their values.
func rowBytes(part map[string][][]any) int64 {
	n := int64(0)
	for table, found := range part {
		n += int64(len(found)) * 24
		charged := map[*any]bool{}
		for i, row := range found {
			if len(row) == 0 || i > 0 && &row[0] == &found[i-1][0] || charged[&row[0]] {
				continue
			}
			if table == "diagnostics" {
				charged[&row[0]] = true
			}
			n += int64(len(row)) * 16
			for _, v := range row {
				if text, ok := v.(string); ok {
					n += int64(len(text))
				}
			}
		}
	}
	return n
}
