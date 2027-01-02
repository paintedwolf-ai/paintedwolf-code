package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReaderFactListsFollowTheCatalog(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	catalog := filepath.Join(root, "config", filepath.FromSlash(config.ReaderFacts.String()))
	skillsDir := filepath.Join(root, "skills")
	write := func(path, data string) {
		t.Helper()
		testutil.FailErr(t, "create directory", os.MkdirAll(filepath.Dir(path), 0o750))
		testutil.FailErr(t, "write file", os.WriteFile(path, []byte(data), 0o600))
	}
	fact := func(name string) string { return "  - {name: " + name + ", type: bool, states: x}\n" }
	family := "families:\n  - {pattern: \"mints.{kind}\", over: evidence_kinds, type: bool, states: x}\n"
	page := func(facts, families string) string {
		return "before <!-- generated:reader-facts -->" + facts + "<!-- /generated:reader-facts --> between " +
			"<!-- generated:reader-fact-families -->" + families + "<!-- /generated:reader-fact-families --> after\n"
	}
	expect := func(want string) {
		t.Helper()
		for _, name := range readerFactSkillPages {
			have, err := os.ReadFile(filepath.Join(skillsDir, name))
			testutil.FailErr(t, "read page", err)
			if !bytes.Equal(have, []byte(want)) {
				t.Fatalf("%s = %q, want %q", name, have, want)
			}
		}
	}
	for _, name := range readerFactSkillPages {
		write(filepath.Join(skillsDir, name), page("", ""))
	}

	write(catalog, "facts:\n"+fact("has_b")+fact("solo.x")+fact("has_a")+fact("one_word")+family)
	if err := syncReaderFactLists(root, skillsDir, true); err == nil {
		t.Fatal("accepted lists that lack the declared facts")
	}
	testutil.FailErr(t, "generate", syncReaderFactLists(root, skillsDir, false))
	expect(page("`has_{a,b}`, `one_word`, `solo.x`", "`mints.<kind>`"))
	testutil.FailErr(t, "check generated lists", syncReaderFactLists(root, skillsDir, true))

	write(catalog, "facts:\n"+fact("has")+fact("has_a")+family)
	testutil.FailErr(t, "regenerate", syncReaderFactLists(root, skillsDir, false))
	expect(page("`has_a`, `has`", "`mints.<kind>`"))

	for _, broken := range []string{"no markers\n", "<!-- /generated:reader-facts --><!-- generated:reader-facts -->\n"} {
		write(filepath.Join(skillsDir, readerFactSkillPages[0]), broken)
		if err := syncReaderFactLists(root, skillsDir, false); err == nil {
			t.Fatalf("accepted a page without a place for the list: %q", broken)
		}
	}
}
