package survey

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// maxUnreadFacts is how many changed files are read ahead for a narrow question.
// With more it reads those it needs, and the rest is read in the
// background. A busy machine reads some 50 files a second of VS Code, so this
// many take under three seconds of the fifteen that a statement has.
const maxUnreadFacts = 128

var _ graph.FactView = (*DatabaseView)(nil)

// errNotListed ends a question about files that a listing leaves out.
var errNotListed = errors.New("question spells out an unlisted file")

// ReadFacts gives read the listed files and one state of their stored facts. It
// can call read twice, and only the last call counts. It reports false when
// the stored facts cannot answer the question.
func (v *DatabaseView) ReadFacts(ctx context.Context, q graph.FactQuestion, read func([]graph.File, bool, *filefacts.Reader) error) (bool, error) {
	if v.Catalog == nil || v.Catalog.Trees == nil {
		return false, nil
	}
	ctx, err := v.Boundary.WithToolProfileSnapshot(ctx, v.Tools.ProfileID())
	if err != nil {
		return false, graph.ErrRevoked
	}
	if err := v.validateScope(ctx); err != nil {
		return false, err
	}
	first := v.files == nil
	for attempt := range 2 {
		err = v.readFacts(ctx, q, read)
		if err == nil {
			err = v.confirmFacts(ctx)
		}
		if first && err != nil {
			v.resetScan()
		}
		if ctx.Err() != nil {
			return false, cmp.Or(err, ctx.Err())
		}
		if attempt > 0 || !first || !errors.Is(err, graph.ErrRevoked) {
			break
		}
	}
	if errors.Is(err, declindex.ErrUnfilled) || errors.Is(err, errNotListed) || errors.Is(err, pagedview.ErrExpired) {
		return false, nil
	}
	return err == nil, err
}

// A graph subset can validate itself inside the fact reader. Its enclosing
// statement confirms the stored rows once the read transaction has closed.
func (v *DatabaseView) confirmFacts(ctx context.Context) error {
	if v.stored == nil || v.readingFacts {
		return v.verifyRead(ctx, nil)
	}
	err := v.readFacts(ctx, graph.FactQuestion{}, func([]graph.File, bool, *filefacts.Reader) error { return nil })
	if errors.Is(err, declindex.ErrUnfilled) || errors.Is(err, errNotListed) || errors.Is(err, pagedview.ErrExpired) {
		return graph.ErrRevoked
	}
	return err
}

func (v *DatabaseView) readFacts(ctx context.Context, q graph.FactQuestion, read func([]graph.File, bool, *filefacts.Reader) error) error {
	v.reads = graph.ReadsPath
	v.ensureScope()
	if err := v.ignored.Err(); err != nil {
		return err
	}
	if err := v.pinGeneration(ctx); err != nil {
		return err
	}
	drafts, err := v.draftText(ctx)
	if err != nil {
		return err
	}
	sel := v.resolve(scanSelection{prefix: q.Prefix})
	query, facts := v.factQuery()
	facts.Drafts, facts.Unwatched, facts.MaxUnread = drafts, true, maxUnreadFacts
	facts.WaitForFill = q.All
	var unread *filefacts.Unread
	var progress *relation.Filling
	answer := func(s declindex.FactSnapshot) error {
		unread, progress = s.Reader.Unread, nil
		if unread.Left() > 0 {
			// A narrow read takes the paths it asks for out of Unread
			// before scanning them. Count only what was already read.
			progress = &relation.Filling{Read: unread.Total - unread.Left(), Total: unread.Total}
			if q.All {
				return progress
			}
		}
		files, partial, err := v.storedFiles(ctx, s)
		if err != nil {
			return err
		}
		if !v.lists(q.Question, sel, files) {
			return errNotListed
		}
		if err := v.pinStored(files); err != nil {
			return err
		}
		v.readingFacts = true
		defer func() { v.readingFacts = false }()
		return read(files, partial, s.Reader)
	}

	// Leave the transaction and the pinned catalog before waiting. A warm
	// read already in progress may cover a different set of files.
	started := false
	for {
		res, err := v.Catalog.Trees.ReadFacts(ctx, query, facts, answer)
		if progress == nil {
			if res.Retry {
				v.fillFacts(ctx)
			}
			return err
		}
		if ctx.Err() != nil {
			return errors.Join(progress, ctx.Err())
		}
		var waiting *relation.Filling
		if !errors.As(err, &waiting) {
			v.fillFacts(ctx)
			return err
		}
		if started {
			return graph.ErrRevoked
		}
		var fill *declindex.Fill
		fill, started = v.fillFacts(ctx)
		if fill == nil {
			if ctx.Err() != nil {
				return errors.Join(progress, ctx.Err())
			}
			return graph.ErrRevoked
		}
		read, stopped := fill.Wait(ctx, unread)
		if stopped != nil {
			progress.Read += read
			return errors.Join(progress, stopped)
		}
		unread, progress = nil, nil
	}
}

// factQuery selects the files that a question over everything can list. Only
// their text tells the rest from those that state no language.
func (v *DatabaseView) factQuery() (sourcecatalog.DeclarationQuery, declindex.FactQuery) {
	return sourcecatalog.DeclarationQuery{
		ProjectID: v.Tools.Identity.ProjectID, Root: sourcecatalog.Root{ID: v.Root.ID, Path: v.Root.Path},
		Scope:     sourcecatalog.FileScope{Audience: sourcecatalog.HumanAudience, IncludeHidden: true},
		Extractor: projectsource.DefaultDeclarationExtractor(),
		Admits:    func(name string) bool { return v.admits(scanSelection{}, name, false) && (graph.IsManifest(name) || !filekind.NamesOther(name)) },
	}, declindex.FactQuery{
		AdmitsDir: func(name string) bool { return v.admits(scanSelection{}, name, true) },
		AdmitsKey: v.Scope.Key + "\x00" + v.ignored.Identity(),
	}
}

// fillFacts outlives the question, so it has a view of its own.
func (v *DatabaseView) fillFacts(ctx context.Context) (*declindex.Fill, bool) {
	background := &DatabaseView{Root: v.Root, Tools: v.Tools, Scope: v.Scope}
	background.ensureScope()
	query, facts := background.factQuery()
	return v.Catalog.Trees.FillFacts(ctx, query, facts)
}

func (v *DatabaseView) draftText(ctx context.Context) (map[string][]byte, error) {
	drafts := v.selectDrafts(scanSelection{})
	texts := make(map[string][]byte, len(drafts))
	if len(drafts) == 0 {
		return texts, nil
	}
	root, err := v.pinned.open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	for _, name := range slices.Sorted(maps.Keys(drafts)) {
		item, added, err := v.pin(ctx, root, name)
		if err != nil {
			return nil, err
		}
		if added {
			v.files[name] = item
		}
		if item.oversized {
			return nil, errNotListed
		}
		text, _, err := v.load(ctx, item)
		if err != nil {
			return nil, err
		}
		texts[name] = []byte(text)
	}
	return texts, nil
}

// storedFiles applies the rule of takes to what is stored.
func (v *DatabaseView) storedFiles(ctx context.Context, s declindex.FactSnapshot) (files []graph.File, partial bool, err error) {
	heads, err := s.Reader.Heads()
	if err != nil {
		return nil, false, err
	}
	stored := make(map[string]*filefacts.Head, len(heads))
	for i := range heads {
		stored[heads[i].Path] = &heads[i]
	}
	root, err := v.pinned.open()
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = root.Close() }()
	partial = s.Partial
	for _, f := range s.Files {
		taken, err := v.takes(ctx, scanSelection{}, f.Path)
		if err != nil {
			return nil, false, err
		}
		if !taken {
			continue
		}
		file := graph.File{Path: f.Path, Digest: f.Digest}
		switch head := stored[f.Path]; {
		case graph.IsManifest(f.Path):
			item, added, err := v.pin(ctx, root, f.Path)
			if err != nil {
				return nil, false, err
			}
			if added {
				v.files[f.Path] = item
			}
			if item == nil || f.Digest != "" && f.Digest != item.file.Digest {
				return nil, false, graph.ErrRevoked
			}
			file = item.file
		case s.Reader.Unread.Has(f.Path):
			// Only its text can tell the language of some files.
			if file.Lang = filekind.LanguageForPath(f.Path); file.Lang == "" {
				s.Reader.Unread.Read(f.Path)
			}
		case head != nil:
			file.Lang, file.Size = head.Lang, head.Size
		case head == nil && f.State == declindex.DeclarationStateError:
			file.Lang = filekind.LanguageForPath(f.Path)
			partial = partial || file.Lang == ""
		}
		if file.Lang == "" && !graph.IsManifest(f.Path) {
			continue
		}
		if len(files) >= v.fileCap() {
			return files, true, nil
		}
		files = append(files, file)
	}
	if s.Reader.Unread.Wanted() {
		return nil, false, filefacts.ErrUnread
	}
	return files, partial, nil
}

// lists reports whether the listed files are all that a question can mean.
func (v *DatabaseView) lists(q relation.Question, sel scanSelection, files []graph.File) bool {
	if q.Path != "" {
		_, found := slices.BinarySearchFunc(files, q.Path, func(f graph.File, name string) int { return strings.Compare(f.Path, name) })
		return found
	}
	if q.Prefix == "" {
		return true
	}
	var matched []graph.File
	for _, f := range files {
		if relation.MatchesPrefix(f.Path, q.Prefix) {
			matched = append(matched, f)
		}
	}
	return v.answeredByIndex(sel, matched)
}

// pinStored holds every statement of an invocation to one state of the files. A
// file that is not read has no digest until a statement needs it.
func (v *DatabaseView) pinStored(files []graph.File) error {
	digests := make(map[string]string, len(files))
	for _, f := range files {
		before, listed := v.stored[f.Path]
		if v.stored != nil && !listed || before != "" && f.Digest != "" && before != f.Digest {
			return graph.ErrRevoked
		}
		if read := v.files[f.Path]; read != nil && f.Digest != "" && read.file.Digest != f.Digest {
			return graph.ErrRevoked
		}
		digests[f.Path] = cmp.Or(f.Digest, before)
	}
	if v.stored != nil && len(v.stored) != len(digests) {
		return graph.ErrRevoked
	}
	v.stored = digests
	return nil
}
