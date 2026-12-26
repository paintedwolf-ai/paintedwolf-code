package symbolsearch

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/projectsource"
)

// confirmMatches makes every retained match answer for its file as it is now.
// A changed file is read again and its matches replaced; one read is enough
// for each file, so a project under constant writing still gets an answer.
func (r *symbolSearchRun) confirmMatches(ctx context.Context, state *Progress) {
	if errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	// The retained files are few and must be confirmed even when time ran out.
	ctx = context.WithoutCancel(ctx)
	replaced := map[projectsource.DeclarationFileKey]bool{}
	var fresh []Match
	checked := map[projectsource.DeclarationFileKey]bool{}
	for _, match := range r.matches {
		key := match.file()
		if checked[key] {
			continue
		}
		checked[key] = true
		if r.unchangedSinceRead(key) {
			continue
		}
		source, err := projectsource.ReadDeclarationSource(r.p, key.RootID, key.Path)
		if err == nil && source.Version.SHA256 == r.versions[key].SHA256 {
			continue
		}
		replaced[key] = true
		var symbols []projectsource.SourceSymbol
		if err == nil {
			symbols, err = source.Declarations(ctx)
		}
		if err != nil {
			state.skipUnread(err)
			continue
		}
		r.versions[key] = source.Version
		fresh = append(fresh, r.pick(projectsource.DeclarationFile{RootID: key.RootID, Path: key.Path}, symbols, source.Content)...)
	}
	if len(replaced) == 0 {
		return
	}
	kept := make([]Match, 0, len(r.matches)+len(fresh))
	for _, match := range r.matches {
		if !replaced[match.file()] {
			kept = append(kept, match)
		}
	}
	r.matches = append(kept, fresh...)
}

// unchangedSinceRead spares a second read of a file this request has read.
func (r *symbolSearchRun) unchangedSinceRead(key projectsource.DeclarationFileKey) bool {
	read := r.versions[key].File
	if !r.readNow[key] || !read.Known {
		return false
	}
	now, err := projectsource.ObserveDeclarationFile(r.p, key.RootID, key.Path)
	return err == nil && now == read
}

// skipUnread names a file that exists but could not be read. A file that is
// gone declares nothing and leaves no gap.
func (p *Progress) skipUnread(err error) {
	if errors.Is(err, projectsource.ErrSourceNotFound) || errors.Is(err, projectsource.ErrSourceIsDirectory) {
		return
	}
	count := 1
	for _, gap := range p.gaps {
		if gap.Reason == projectsource.DeclarationFilesSkipped {
			count += gap.Count
		}
	}
	p.gaps = mergeDeclarationGap(p.gaps, projectsource.DeclarationGap{Reason: projectsource.DeclarationFilesSkipped, Count: count})
}
