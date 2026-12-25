package gitcmd

import (
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

// Every Git form that can print file content is run over a repository whose
// credential files were added, changed and removed. A form that prints
// a value has recorded the file that held it, and prints none of it when the
// record fails. The planted values say which file each came from.
func TestGitOutputRecordsTheCredentialFilesItShows(t *testing.T) {
	t.Parallel()
	h := newEmptyHarness(t)
	const plain = "plain-text-value"
	values := map[string]string{
		"first-root-value-1a2b": ".env", "second-root-value-3c4d": ".env", "third-root-value-5e6f": ".env",
		"nested-value-7g8h": "sub dir/.env.local", "committed-value-9i0j": "gone/.env",
	}
	h.write("notes.txt", "NOTE="+plain+"\n")
	h.write(".env", "KEEP=1\nTOKEN=first-root-value-1a2b\n")
	h.write("gone/.env", "OTHER=committed-value-9i0j\n")
	h.write("sub dir/keep.txt", "kept\n")
	h.write("sub dir/.env.local", "NESTED=nested-value-7g8h\n")
	h.git("add", "-A")
	h.git("commit", "-q", "-m", "add files")
	h.write(".env", "KEEP=1\nTOKEN=second-root-value-3c4d\n")
	h.write("notes.txt", "NOTE="+plain+"-changed\n")
	h.git("rm", "-q", "-r", "gone")
	h.git("add", "-A")
	h.git("commit", "-q", "-m", "change files")
	h.git("rm", "-q", "sub dir/.env.local")
	h.write(".env", "KEEP=1\nTOKEN=third-root-value-5e6f\n")

	forms := [][]string{
		{"git", "diff"}, {"git", "diff", "-U0"}, {"git", "diff", "HEAD"}, {"git", "diff", "--cached"}, {"git", "diff", "HEAD~1", "HEAD"},
		{"git", "diff", "HEAD~1", "HEAD", "--", "notes.txt"}, {"git", "diff", "--stat", "HEAD~1"}, {"git", "-C", "sub dir", "diff", "HEAD~1"},
		{"git", "log", "-p"}, {"git", "log", "-p", "--graph"}, {"git", "log", "-p", "--oneline"}, {"git", "log", "-p", "--reverse"}, {"git", "log", "--stat"},
		{"git", "log", "-p", "--format=%s"}, {"git", "show"}, {"git", "show", "HEAD~1"}, {"git", "show", "--oneline"}, {"git", "show", "-s"},
		{"git", "show", "HEAD:.env"}, {"git", "show", "HEAD~1:gone/.env"}, {"git", "show", "HEAD:notes.txt"}, {"git", "show", "HEAD:"}, {"git", "show", ":.env"},
		{"git", "cat-file", "-p", "HEAD:.env"}, {"git", "cat-file", "-s", "HEAD:.env"}, {"git", "cat-file", "-p", "HEAD~1:sub dir/.env.local"},
		// Blame dates an uncommitted line with the current time, so only -s reads the working tree.
		{"git", "blame", "HEAD", "--", ".env"}, {"git", "blame", "-s", ".env"}, {"git", "blame", "--porcelain", "HEAD", "--", ".env"}, {"git", "blame", "-L", "2,2", "HEAD~1", "--", ".env"}, {"git", "blame", "notes.txt"},
		{"git", "grep", "value"}, {"git", "grep", "value", "HEAD"}, {"git", "grep", "value", "HEAD~1", "--", "gone"}, {"git", "grep", "--cached", "value"},
	}
	shown := map[string]bool{}
	for _, words := range forms {
		label := strings.Join(words, " ")
		reads := &nativefixture.CredentialReads{}
		h.tc.Effects.CredentialFiles = reads
		got := h.exec(words...)
		testutil.FailErr(t, label, got.err)
		var want []string
		for value, file := range values {
			if !strings.Contains(got.stdout, value) {
				continue
			}
			shown[file] = true
			want = append(want, file)
			if !strings.Contains(reads.Content(file), value) {
				t.Errorf("%s printed a value of %s; recorded files = %v, content %q", label, file, reads.Files(), reads.Content(file))
			}
		}
		if len(want) == 0 && len(reads.Files()) > 0 {
			t.Errorf("%s printed no credential value but recorded %v", label, reads.Files())
		}

		refused := errors.New("record refused")
		h.tc.Effects.CredentialFiles = &nativefixture.CredentialReads{Refuse: refused}
		blocked := h.exec(words...)
		if len(want) > 0 && !errors.Is(blocked.err, refused) {
			t.Errorf("%s without a record: err = %v", label, blocked.err)
		}
		for value := range values {
			if strings.Contains(blocked.stdout, value) {
				t.Errorf("%s printed a credential value although its record failed", label)
			}
		}

		h.tc.Effects.CredentialFiles = nil
		if unrecorded := h.exec(words...); unrecorded.stdout != got.stdout {
			t.Errorf("%s output changed while it was recorded:\n%q\nwant\n%q", label, got.stdout, unrecorded.stdout)
		}
	}
	for _, file := range values {
		if !shown[file] {
			t.Errorf("no form showed %s", file)
		}
	}
}

// Quiet, name-only, count, and binary git grep matches reveal whether a
// credential file matched, so each records the credential read and delivers
// nothing when recording fails.
func TestGitGrepSummaryAndBinaryMatchesRecordCredentialFiles(t *testing.T) {
	t.Parallel()
	h := newEmptyHarness(t)
	h.write(".env", "TOKEN=secret-grep-value\n")
	h.write("binary/.env", "TOKEN=binary-secret-value\x00tail\n")
	h.git("add", "-A")
	h.git("commit", "-q", "-m", "add credential files")

	for _, tc := range []struct {
		name string
		argv []string
		file string
		want string
	}{
		{"quiet", []string{"git", "grep", "-q", "secret-grep-value", "--", ".env"}, ".env", "secret-grep-value"},
		{"names", []string{"git", "grep", "-l", "secret-grep-value", "--", ".env"}, ".env", "secret-grep-value"},
		{"count", []string{"git", "grep", "-c", "secret-grep-value", "--", ".env"}, ".env", "secret-grep-value"},
		{"binary", []string{"git", "grep", "binary-secret-value", "--", "binary/.env"}, "binary/.env", "binary-secret-value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := &nativefixture.CredentialReads{}
			h.tc.Effects.CredentialFiles = reads
			got := h.exec(tc.argv...)
			testutil.FailErr(t, tc.name, got.err)
			if !strings.Contains(reads.Content(tc.file), tc.want) {
				t.Fatalf("%s did not record %s; files=%v content=%q", tc.name, tc.file, reads.Files(), reads.Content(tc.file))
			}

			refused := errors.New("record refused")
			h.tc.Effects.CredentialFiles = &nativefixture.CredentialReads{Refuse: refused}
			blocked := h.exec(tc.argv...)
			if !errors.Is(blocked.err, refused) || blocked.stdout != "" {
				t.Fatalf("%s without record: stdout=%q err=%v", tc.name, blocked.stdout, blocked.err)
			}
		})
	}
}
