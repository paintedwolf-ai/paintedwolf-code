package sourcecatalog

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// mentionFolder asks about files on disk, with unsaved text in place of some.
type mentionFolder struct {
	t       *testing.T
	root    string
	catalog *Catalog
	paths   []string
	unsaved map[string]string
	refused string
	reads   atomic.Int64
}

func newMentionFolder(t *testing.T, files map[string]string) *mentionFolder {
	f := &mentionFolder{t: t, root: t.TempDir(), catalog: New(), unsaved: map[string]string{}}
	f.catalog.Literals.cache.versionOf = fixtureFileVersion
	for path, text := range files {
		writeLiteralFixture(t, f.root, path, text)
		f.paths = append(f.paths, path)
	}
	slices.Sort(f.paths)
	return f
}

func (f *mentionFolder) entry(path string) Entry {
	info, err := os.Stat(filepath.Join(f.root, path))
	testutil.FailErr(f.t, "stat "+path, err)
	return Entry{Path: path, Size: info.Size(), Mode: uint32(info.Mode()), Modified: info.ModTime()}
}

// index lets the literal index read every file.
func (f *mentionFolder) index() {
	for _, path := range f.paths {
		entry := f.entry(path)
		content, err := os.ReadFile(filepath.Join(f.root, path))
		testutil.FailErr(f.t, "read "+path, err)
		read := f.catalog.Literals.BeginRead(f.root, entry, f.catalog.Literals.cache.versionOf(f.root, entry))
		if read != nil && !captureObserved(read, f.t.Context(), content) {
			f.t.Fatalf("the index did not take %s", path)
		}
	}
}

func (f *mentionFolder) query(word string) MentionQuery {
	return MentionQuery{Root: f.root, Word: word,
		Entry: func(path string) (Entry, bool) {
			_, open := f.unsaved[path]
			return f.entry(path), !open
		},
		Read: func(path string) (string, error) {
			f.reads.Add(1)
			if path == f.refused {
				return "", errors.New("refused")
			}
			if text, open := f.unsaved[path]; open {
				return text, nil
			}
			text, err := os.ReadFile(filepath.Join(f.root, path))
			return string(text), err
		}}
}

func (f *mentionFolder) expect(indexed bool, want ...Mention) {
	f.t.Helper()
	ask := f.catalog.Literals.Mentions
	if indexed {
		ask = f.catalog.Literals.IndexedMentions
	}
	f.reads.Store(0)
	got, err := ask(f.t.Context(), f.query("Total"), f.paths)
	testutil.FailErr(f.t, "ask for the word", err)
	if !slices.Equal(got, want) {
		f.t.Fatalf("%q mention the word as %v, want %v", f.paths, got, want)
	}
	if indexed && f.reads.Load() != 0 {
		f.t.Fatalf("the index alone read %d texts", f.reads.Load())
	}
}

func TestMentionsAreTheSameWithAndWithoutTheIndex(t *testing.T) {
	f := newMentionFolder(t, map[string]string{"a.py": "def TOTAL(): pass\n", "b.py": "", "c.py": "unrelated text\n"})
	f.expect(true, MentionUnknown, MentionAbsent, MentionUnknown)
	f.expect(false, MentionPresent, MentionAbsent, MentionAbsent)
	f.index()
	f.expect(true, MentionPossible, MentionAbsent, MentionAbsent)
	f.expect(false, MentionPresent, MentionAbsent, MentionAbsent)
	if f.reads.Load() != 1 {
		t.Fatalf("%d texts were read for the one file that the index leaves open", f.reads.Load())
	}
}

func TestAChangedOrUnsavedTextIsNotAnsweredFromTheIndex(t *testing.T) {
	f := newMentionFolder(t, map[string]string{"a.py": "first text\n", "b.py": "first text\n", "c.py": "first text\n"})
	f.index()
	writeLiteralFixture(t, f.root, "a.py", "now it says total\n")
	f.unsaved["b.py"] = "total\n"
	f.expect(true, MentionUnknown, MentionUnknown, MentionAbsent)
	f.expect(false, MentionPresent, MentionPresent, MentionAbsent)
}

func TestATextThatCannotBeReadIsUnknown(t *testing.T) {
	f := newMentionFolder(t, map[string]string{"a.py": "total\n", "b.py": "other\n"})
	f.refused = "a.py"
	f.expect(false, MentionUnknown, MentionAbsent)
}
