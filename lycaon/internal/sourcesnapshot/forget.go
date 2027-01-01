package sourcesnapshot

import "context"

// forgetBatch bounds one delete of vanished cache rows.
const forgetBatch = 1024

// forgetVanished removes cached paths absent from a complete survey. It
// merges the observation index with the survey a page at a time.
func (s *Store) forgetVanished(ctx context.Context, c *rootCandidate) error {
	for _, b := range c.boundaries {
		if b.Budgeted() {
			return nil
		}
	}
	admitted := surveyedPaths{kept: c.kept, staged: c.stagedEntries(s)}
	var stale []string
	err := s.observations.ForEachPath(ctx, c.root.Path, func(observed string) error {
		held, err := admitted.holds(ctx, observed)
		if err != nil {
			return err
		}
		if !held {
			stale = append(stale, observed)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return s.forgetPaths(ctx, c.root.Path, stale)
}

// surveyedPaths answers membership for paths asked in ascending order.
type surveyedPaths struct {
	kept   *surveyBase
	staged *stagedEntries
}

func (p surveyedPaths) holds(ctx context.Context, path string) (bool, error) {
	if held, err := p.kept.holds(ctx, path); err != nil || held {
		return held, err
	}
	for {
		entry, ok, err := p.staged.peek(ctx)
		if err != nil || !ok || entry.Path > path {
			return false, err
		}
		if entry.Path == path {
			return true, nil
		}
		p.staged.next()
	}
}

// forgetPaths drops cache rows in bounded batches.
func (s *Store) forgetPaths(ctx context.Context, rootPath string, paths []string) error {
	for len(paths) > 0 {
		batch := paths[:min(forgetBatch, len(paths))]
		paths = paths[len(batch):]
		if err := s.observations.DeletePaths(ctx, rootPath, batch); err != nil {
			return err
		}
	}
	return nil
}
