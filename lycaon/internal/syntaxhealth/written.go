package syntaxhealth

import (
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/tsparse"
)

// maxHeldFiles bounds the texts one call keeps to tell new faults from older ones.
const maxHeldFiles = 64

// Before is the text that a write replaced. Its zero value is no file.
type Before struct {
	Text    string
	Exists  bool
	Unknown bool
}

// BeforeText is the replaced text, or no file where text is nil.
func BeforeText(text *string) Before {
	if text == nil {
		return Before{}
	}
	return Before{Text: *text, Exists: true}
}

// Written follows what a call does to its text files, in order, so that its
// result describes what the call left and not a state in between.
type Written struct{ steps []step }

type step struct {
	path string
	kind stepKind
	from string
	file writtenFile
}

type stepKind int

const (
	stepWrote stepKind = iota
	stepMoved
	stepGone
)

// writtenFile is a file whose last written text has a finding. Any other file
// is not kept.
type writtenFile struct {
	path   string
	before Before
	after  string
	report Report
	// quiet is set when the writes left only older faults away from what changed.
	quiet bool
	// unheld is set when the texts were over the bound and dropped.
	unheld bool
}

// Checked is one written file and what the check says of it.
type Checked struct{ step step }

// Check reads a written text. A text that no parser of the host reads has no
// finding, now or later.
func Check(ctx context.Context, path string, before Before, after string) Checked {
	report := Analyze(ctx, "", path, []byte(after), tsparse.Validation)
	file := writtenFile{path: path, report: report}
	if report.Status == StatusBroken {
		file.before, file.after = before, after
		file.quiet = len(file.places(ctx)) == 0
	}
	return Checked{step{path: path, kind: stepWrote, file: file}}
}

// Wrote records a checked write.
func (w *Written) Wrote(checked Checked) { w.add(checked.step) }

// Moved records that a file or folder took another path. replaced is the text
// that was there.
func (w *Written) Moved(from, to string, replaced Before) {
	w.add(step{path: to, kind: stepMoved, from: from, file: writtenFile{before: replaced}})
}

// Gone records that a file or folder was removed.
func (w *Written) Gone(path string) { w.add(step{path: path, kind: stepGone}) }

// Merge appends what a part of the call did. What comes before the first write
// has no written file to move or remove.
func (w *Written) Merge(part Written) {
	for _, item := range part.steps {
		if item.kind == stepWrote || len(w.steps) > 0 {
			w.add(item)
		}
	}
}

// Take returns the record and starts an empty one.
func (w *Written) Take() Written {
	taken := *w
	w.steps = nil
	return taken
}

func (w *Written) add(item step) {
	if last := len(w.steps) - 1; last >= 0 && item.kind == stepWrote && w.steps[last].kind == stepWrote && w.steps[last].path == item.path {
		item.file = continued(w.steps[last].file, item.file)
		w.steps[last] = item
		return
	}
	if item.kind == stepWrote && item.file.report.Status == StatusBroken && w.full(item.file) {
		report := Report{Status: StatusBroken, Language: item.file.report.Language}
		item.file = writtenFile{path: item.path, report: report, quiet: item.file.quiet, unheld: true}
	}
	w.steps = append(w.steps, item)
}

// full reports whether the texts of next would be over the bound. Files that
// were repaired or removed since are not held, and one that is held stays so.
// Quiet files are counted apart, so that they never displace one with a finding.
func (w *Written) full(next writtenFile) bool {
	if len(w.steps) < maxHeldFiles {
		return false
	}
	count := 0
	for _, file := range w.left() {
		if file.report.Status != StatusBroken || file.unheld {
			continue
		}
		if file.path == next.path && (next.quiet || !file.quiet) {
			return false
		}
		if file.quiet == next.quiet {
			count++
		}
	}
	return count >= maxHeldFiles
}

// continued joins two writes of one file: what the call changed runs from the
// text before the first. A write starts over after one that left no fault, one in
// another language, and a quiet one whose texts were dropped.
func continued(earlier, next writtenFile) writtenFile {
	if earlier.report.Status == StatusBroken && next.report.Status == StatusBroken && earlier.report.Language == next.report.Language && !(earlier.quiet && earlier.unheld) {
		next.before, next.unheld, next.quiet = earlier.before, next.unheld || earlier.unheld, next.quiet && earlier.quiet
	}
	return next
}

// left returns the files with a finding as the call left them, in the order of
// their first write.
func (w *Written) left() []writtenFile {
	var files []writtenFile
	index := func(path string) int {
		return slices.IndexFunc(files, func(file writtenFile) bool { return file.path == path })
	}
	under := func(path, folder string) bool { return path == folder || strings.HasPrefix(path, folder+"/") }
	for _, item := range w.steps {
		switch item.kind {
		case stepWrote:
			if at := index(item.path); at >= 0 {
				files[at] = continued(files[at], item.file)
			} else {
				files = append(files, item.file)
			}
		case stepMoved:
			files = slices.DeleteFunc(files, func(file writtenFile) bool { return under(file.path, item.path) && !under(file.path, item.from) })
			for i := range files {
				if !under(files[i].path, item.from) {
					continue
				}
				files[i].path = item.path + strings.TrimPrefix(files[i].path, item.from)
				if item.file.before.Exists || item.file.before.Unknown {
					files[i].before = item.file.before
				}
			}
		case stepGone:
			files = slices.DeleteFunc(files, func(file writtenFile) bool { return under(file.path, item.path) })
		}
	}
	return slices.DeleteFunc(files, func(file writtenFile) bool {
		return file.report.Status == StatusClean || file.report.Status == StatusUnsupported || file.quiet && file.unheld
	})
}
