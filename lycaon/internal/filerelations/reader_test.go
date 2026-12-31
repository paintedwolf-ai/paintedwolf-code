package filerelations_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filerelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func write(t *testing.T, dir, rel, content string) {
	t.Helper()
	name := filepath.Join(dir, filepath.FromSlash(rel))
	testutil.FailErr(t, "folder", os.MkdirAll(filepath.Dir(name), 0o755))
	testutil.FailErr(t, "file", os.WriteFile(name, []byte(content), 0o640))
}

func bind(dir string, visible func(string) bool) *recordrelations.Readers {
	readers := &recordrelations.Readers{}
	filerelations.Bind(readers, filerelations.Config{RootID: "root", RootDir: dir, Visible: visible})
	return readers
}

func everything(string) bool { return true }

func TestPatternsAndPathsSelectFiles(t *testing.T) {
	dir := t.TempDir()
	for _, rel := range []string{"dist/app.js", "dist/maps/app.map", "distant.txt", "src/a.go", "src/private/key", ".git/HEAD"} {
		write(t, dir, rel, "x")
	}
	testutil.FailErr(t, "link", os.Symlink("src", filepath.Join(dir, "linked")))
	readers := bind(dir, func(rel string) bool { return !strings.HasPrefix(rel, "src/private") })
	like := func(text string) recordrelations.Request {
		return recordrelations.Request{Patterns: []recordrelations.Pattern{{Text: text}}}
	}
	glob := func(text string) recordrelations.Request {
		return recordrelations.Request{Patterns: []recordrelations.Pattern{{Text: text, Glob: true}}}
	}
	path := func(rel string) recordrelations.Request {
		return recordrelations.Request{Equal: map[string]any{"path": rel}}
	}
	for name, test := range map[string]struct {
		req  recordrelations.Request
		want []string
	}{
		"everything":       {recordrelations.Request{}, []string{".git", "dist", "dist/app.js", "dist/maps", "dist/maps/app.map", "distant.txt", "linked", "src", "src/a.go"}},
		"folder":           {like("dist/%"), []string{"dist/app.js", "dist/maps", "dist/maps/app.map"}},
		"letter case":      {like("DIST/%"), []string{"dist/app.js", "dist/maps", "dist/maps/app.map"}},
		"glob letter case": {glob("DIST/*"), nil},
		"glob":             {glob("dist/m*"), []string{"dist/maps", "dist/maps/app.map"}},
		"part of a name":   {like("dista%"), []string{"distant.txt"}},
		"path":             {path("dist/app.js"), []string{"dist/app.js"}},
		"missing path":     {path("dist/none/app.js"), nil},
		"below a file":     {path("distant.txt/app.js"), nil},
		"outside":          {path("../root"), nil},
		"hidden":           {path("src/private/key"), nil},
		"other root":       {recordrelations.Request{Equal: map[string]any{"root_id": "other"}}, nil},
	} {
		rows, gaps, err := readers.ObservedFiles(t.Context(), test.req)
		testutil.FailErr(t, name, err)
		var got []string
		for _, row := range rows {
			got = append(got, row.Path)
		}
		slices.Sort(got)
		if !slices.Equal(got, test.want) || len(gaps) != 0 {
			t.Errorf("%s: got %q with gaps %v, want %q", name, got, gaps, test.want)
		}
	}
}

func TestColumnsDescribeTheEntry(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.txt", "content")
	testutil.FailErr(t, "link", os.Symlink("nowhere", filepath.Join(dir, "link")))
	rows, gaps, err := bind(dir, everything).ObservedFiles(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read", err)
	if len(rows) != 2 || len(gaps) != 0 {
		t.Fatalf("rows %+v gaps %v", rows, gaps)
	}
	sum := sha256.Sum256([]byte("content"))
	file, link := rows[0], rows[1]
	if file.Kind != "file" || file.Size == nil || *file.Size != 7 || file.Mode == nil || *file.Mode != "0640" ||
		file.ContentSha256 == nil || *file.ContentSha256 != hex.EncodeToString(sum[:]) {
		t.Errorf("file = %+v", file)
	}
	if link.Kind != "symlink" || link.Size != nil || link.ContentSha256 != nil {
		t.Errorf("link = %+v", link)
	}
}

// Files that cannot be read leave the answer incomplete, never shorter without
// a word.
func TestUnreadableFoldersAreReported(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "closed/a.txt", "x")
	for name, target := range map[string]string{"checkout": filepath.Join(dir, "gone"), "file": filepath.Join(dir, "closed", "a.txt")} {
		_, gaps, err := bind(target, everything).ObservedFiles(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, name, err)
		if len(gaps) != 1 || gaps[0].Reason != recordrelations.ReasonFileUnreadable {
			t.Errorf("%s: gaps %v", name, gaps)
		}
	}
}

// Whatever changes just after a path is announced shows in the rows, and each
// path whose change could alter the rows is announced.
func TestReadsAnnouncePathsFirst(t *testing.T) {
	for name, test := range map[string]struct {
		before string // exists from the start
		at     string // the change happens when this path is announced
		req    recordrelations.Request
		follow []string
	}{
		"file in a listed folder": {"dist/old.js", "dist", recordrelations.Request{Patterns: []recordrelations.Pattern{{Text: "dist/%"}}, Columns: map[string]bool{"path": true}}, []string{".", "dist"}},
		"content of a listed file": {"dist/old.js", "dist", recordrelations.Request{Patterns: []recordrelations.Pattern{{Text: "dist/%"}}, Columns: map[string]bool{"size": true}},
			[]string{".", "dist", "dist/app.js", "dist/old.js"}},
		"missing folder": {"a.txt", ".", recordrelations.Request{Equal: map[string]any{"path": "dist/app.js"}, Columns: map[string]bool{"path": true}}, []string{".", "dist", "dist/app.js"}},
		"missing file":   {"dist/old.js", "dist", recordrelations.Request{Equal: map[string]any{"path": "dist/app.js"}, Columns: map[string]bool{"path": true}}, []string{"dist", "dist/app.js"}},
	} {
		dir := t.TempDir()
		write(t, dir, test.before, "x")
		var followed []string
		ctx := recordrelations.WithFollower(t.Context(), func(path string) error {
			if _, err := os.Stat(path); err != nil {
				return err
			}
			rel, err := filepath.Rel(dir, path)
			testutil.FailErr(t, "relative", err)
			rel = filepath.ToSlash(rel)
			if !slices.Contains(followed, rel) {
				followed = append(followed, rel)
			}
			if rel == test.at {
				write(t, dir, "dist/app.js", "new")
			}
			return nil
		})
		rows, _, err := bind(dir, everything).ObservedFiles(ctx, test.req)
		testutil.FailErr(t, name, err)
		if !slices.ContainsFunc(rows, func(row recordrelations.ObservedFilesRow) bool { return row.Path == "dist/app.js" }) {
			t.Errorf("%s: a file made after the announcement is missing from %+v", name, rows)
		}
		slices.Sort(followed)
		if !slices.Equal(followed, test.follow) {
			t.Errorf("%s: followed %q, want %q", name, followed, test.follow)
		}
	}
}

// A name that goes away between the look at it and its announcement is told of
// again when it comes back.
func TestANameThatVanishesDuringTheReadIsStillFollowed(t *testing.T) {
	for _, comesBack := range []bool{false, true} {
		dir := t.TempDir()
		write(t, dir, "dist/app.js", "old")
		var followed []string
		ctx := recordrelations.WithFollower(t.Context(), func(path string) error {
			rel, err := filepath.Rel(dir, path)
			testutil.FailErr(t, "relative", err)
			if rel == "dist" && len(followed) == 0 {
				testutil.FailErr(t, "remove", os.RemoveAll(path))
			}
			followed = append(followed, rel)
			if _, err := os.Stat(path); err != nil {
				return err
			}
			if rel == "." && comesBack {
				write(t, dir, "dist/app.js", "new")
			}
			return nil
		})
		rows, _, err := bind(dir, everything).ObservedFiles(ctx, recordrelations.Request{Equal: map[string]any{"path": "dist/app.js"}, Columns: map[string]bool{"path": true}})
		testutil.FailErr(t, "read", err)
		if !slices.Contains(followed, ".") || (len(rows) == 1) != comesBack {
			t.Errorf("comes back %t: %d rows after following %q", comesBack, len(rows), followed)
		}
	}
}

func TestFollowerRefusalEndsTheRead(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "a.txt", "x")
	refused := errors.New("too many")
	ctx := recordrelations.WithFollower(t.Context(), func(string) error { return refused })
	for _, req := range []recordrelations.Request{{}, {Equal: map[string]any{"path": "a.txt"}}} {
		if _, _, err := bind(dir, everything).ObservedFiles(ctx, req); !errors.Is(err, refused) {
			t.Errorf("read went on without following: %v", err)
		}
	}
}

func TestNamedPathsReturnExactlyTheirListingRows(t *testing.T) {
	root := t.TempDir()
	names := []string{"a.go", "tree/a.go", "tree/.git/index", ".git/HEAD", "tree/space [2]", "tree/naïve", "tree/private/a", "odd\\name"}
	for _, name := range names {
		write(t, root, name, "data")
	}
	testutil.FailErr(t, "link tree", os.Symlink("tree", filepath.Join(root, "linked")))
	testutil.FailErr(t, "link file", os.Symlink("a.go", filepath.Join(root, "file-link")))
	read := bind(root, func(name string) bool { return name != "tree/private" }).ObservedFiles
	listing, gaps, err := read(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "list root", err)
	if len(gaps) != 1 || gaps[0].Reason != recordrelations.ReasonFileUnreadable || gaps[0].Count != 1 {
		t.Fatalf("unrepresentable name: %+v", gaps)
	}
	byName := map[string]recordrelations.ObservedFilesRow{}
	for _, row := range listing {
		byName[row.Path] = row
		names = append(names, row.Path)
	}
	for _, name := range append(names, "linked/a.go", "linked/private/a", "file-link/child", "tree/../a.go", "absent") {
		got, _, err := read(t.Context(), recordrelations.Request{Equal: map[string]any{"path": name}})
		testutil.FailErr(t, "read "+name, err)
		row, listed := byName[name]
		if !listed && len(got) != 0 || listed && (len(got) != 1 || !reflect.DeepEqual(got[0], row)) {
			t.Errorf("%s: listed %t as %+v, named %+v", name, listed, row, got)
		}
	}
}
