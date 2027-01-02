package syntaxhealth

import (
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/tsparse"
)

// maxHeldFiles bounds the files with a finding whose texts one call keeps to
// tell new faults from older ones, and apart from them the files without one.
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

func (b Before) absent() bool { return !b.Exists && !b.Unknown }

// Written is what a call, or a part of one, did to its text files: the state of
// each file with a finding, and the changes of place that apply to files an
// earlier part wrote.
type Written struct {
	files []writtenFile
	steps []step
	// settled are the sound files since the last move, each with its language.
	settled map[string]string
}

// step is a change that an earlier part's files follow. It holds no text.
type step struct {
	kind     stepKind
	path     string
	from     string
	replaces bool
	language string
}

type stepKind int

const (
	stepSettled stepKind = iota
	stepMoved
	stepGone
)

// weight orders files by what there is to say of them.
type weight int

const (
	newFaults weight = iota
	earlierFaults
	nothingToName
)

// writtenFile is a file that the call left with a finding, or whose first text
// is needed if it gets a name of its first language again.
type writtenFile struct {
	path string
	// origin is the text before the call, read as originLanguage.
	origin         Before
	originLanguage string
	after          string
	report         Report
	weight         weight
	// unheld is set when the texts were over the bound and dropped.
	unheld bool
}

// base is the text whose faults are older ones of this file.
func (f writtenFile) base() Before {
	if f.originLanguage != f.report.Language {
		return Before{}
	}
	return f.origin
}

func (f writtenFile) held() bool { return f.after != "" || f.origin.Text != "" }

func (f writtenFile) hasFinding() bool {
	return f.report.Status == StatusBroken && f.weight != nothingToName
}

// dropped is f without its texts.
func (f writtenFile) dropped() writtenFile {
	if f.origin.Exists {
		f.origin = Before{Unknown: true}
	}
	f.after, f.unheld = "", f.report.Status == StatusBroken
	if f.unheld {
		f.report = Report{Status: StatusBroken, Language: f.report.Language}
	}
	return f
}

// carried is f under a name or with a text that has no finding.
func (f writtenFile) carried() writtenFile {
	f.after, f.report, f.unheld = "", Report{}, false
	return f
}

// Check reads a written text. A text that no parser of the host reads has no
// finding.
func Check(ctx context.Context, path string, before Before, after string) Written {
	var written Written
	written.record(checkFile(ctx, path, before, languageOf(ctx, path, after), after))
	return written
}

// CheckMove reads a file that took another path. text is what it holds, and
// replaced is the text that was there.
func CheckMove(ctx context.Context, from, to string, text, replaced Before) Written {
	was, is := languageOf(ctx, from, text.Text), languageOf(ctx, to, text.Text)
	var written Written
	if replaced.absent() && was == is {
		written.Moved(from, to)
		return written
	}
	if !text.Exists {
		written.Gone(from)
		written.Gone(to)
		return written
	}
	written.apply(step{kind: stepMoved, path: to, from: from, replaces: !replaced.absent()})
	origin, language := text, was
	if !replaced.absent() {
		origin, language = replaced, is
	}
	file := checkFile(ctx, to, origin, language, text.Text)
	written.record(file)
	if sound(file.report) && replaced.absent() && was != "" && Analyze(ctx, was, from, []byte(text.Text), tsparse.Validation).Status == StatusBroken {
		file.weight = nothingToName
		written.put(file.carried())
	}
	return written
}

func sound(report Report) bool {
	return report.Status == StatusClean || report.Status == StatusUnsupported
}

func checkFile(ctx context.Context, path string, origin Before, originLanguage, after string) writtenFile {
	if originLanguage == "" {
		origin = Before{}
	}
	file := writtenFile{path: path, origin: origin, originLanguage: originLanguage, after: after}
	file.report = Analyze(ctx, "", path, []byte(after), tsparse.Validation)
	if file.report.Failure != nil {
		file.after = ""
	}
	if file.report.Status == StatusBroken {
		file.weight = nothingToName
		if places := file.places(ctx); len(places) > 0 {
			file.weight = newFaults
			if places[0].age == ageEarlier {
				file.weight = earlierFaults
			}
		}
	}
	return file
}

// languageOf names the language whose parser reads a text, if there is one.
func languageOf(ctx context.Context, path, text string) string {
	entry := resolveEntry(ctx, "", path, []byte(text))
	if entry == nil || !supported(entry.Name) {
		return ""
	}
	return entry.Name
}

func (w *Written) record(file writtenFile) {
	if sound(file.report) {
		w.apply(step{kind: stepSettled, path: file.path, language: file.report.Language})
		return
	}
	w.put(file)
}

// Moved records that a folder, or a file that is read as before, took a path
// where nothing was.
func (w *Written) Moved(from, to string) { w.apply(step{kind: stepMoved, path: to, from: from}) }

// Gone records that a file or folder was removed.
func (w *Written) Gone(path string) { w.apply(step{kind: stepGone, path: path}) }

// Merge adds what the next part of the call did.
func (w *Written) Merge(part Written) {
	for _, item := range part.steps {
		w.apply(item)
	}
	for _, file := range part.files {
		w.put(file)
	}
}

// Take returns the record and starts an empty one.
func (w *Written) Take() Written {
	taken := *w
	*w = Written{}
	return taken
}

func (w *Written) index(path string) int {
	return slices.IndexFunc(w.files, func(file writtenFile) bool { return file.path == path })
}

func (w *Written) apply(item step) {
	language, known := w.settled[item.path]
	if item.kind != stepSettled || !known || language != item.language {
		w.steps = append(w.steps, item)
	}
	switch item.kind {
	case stepSettled:
		if w.settled == nil {
			w.settled = map[string]string{}
		}
		w.settled[item.path] = item.language
		w.settle(item.path, item.language)
	case stepMoved:
		w.settled = nil
		w.move(item)
	case stepGone:
		w.files = slices.DeleteFunc(w.files, func(file writtenFile) bool { return under(file.path, item.path) })
	}
}

// settle ends the finding of a file. Its first text is still needed where this
// one is not read in the same language.
func (w *Written) settle(path, language string) {
	at := w.index(path)
	if at < 0 {
		return
	}
	if file := w.files[at]; language == "" || file.originLanguage != language && !file.origin.absent() {
		w.files[at] = w.bounded(file.carried())
		return
	}
	w.files = slices.Delete(w.files, at, at+1)
}

func under(path, folder string) bool { return path == folder || strings.HasPrefix(path, folder+"/") }

// move gives files their new path. A file that replaces another takes over what
// was there before the call.
func (w *Written) move(item step) {
	if item.path == item.from {
		return
	}
	if at := w.index(item.path); at >= 0 && item.replaces {
		w.files[at] = w.bounded(w.files[at].carried())
	}
	w.files = slices.DeleteFunc(w.files, func(file writtenFile) bool {
		if item.replaces {
			return file.path == item.from
		}
		return under(file.path, item.path) && !under(file.path, item.from)
	})
	for i := range w.files {
		if under(w.files[i].path, item.from) {
			w.files[i].path = item.path + strings.TrimPrefix(w.files[i].path, item.from)
		}
	}
}

// put sets the state of a file. What the call changed runs from the text before
// its first write.
func (w *Written) put(next writtenFile) {
	at := w.index(next.path)
	if at < 0 {
		w.files = append(w.files, w.bounded(next))
		return
	}
	if first := w.files[at]; !first.unheld || first.weight != nothingToName {
		next.origin, next.originLanguage = first.origin, first.originLanguage
		next.weight = min(next.weight, first.weight)
	}
	if next.unheld {
		next = next.dropped()
	}
	w.files[at] = w.bounded(next)
}

// bounded is next, without its texts when too many are held. A file with a new
// fault goes before one with earlier faults only.
func (w *Written) bounded(next writtenFile) writtenFile {
	if !next.held() {
		return next
	}
	count, earlier := 0, -1
	for i, file := range w.files {
		if file.path == next.path || !file.held() || file.hasFinding() != next.hasFinding() {
			continue
		}
		count++
		if file.weight == earlierFaults {
			earlier = i
		}
	}
	if count < maxHeldFiles {
		return next
	}
	if next.hasFinding() && next.weight == newFaults && earlier >= 0 {
		w.files[earlier] = w.files[earlier].dropped()
		return next
	}
	return next.dropped()
}
