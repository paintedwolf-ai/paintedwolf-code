package programtest

import "testing"

// addPlatformCorpusEntries records why the POSIX-only entries are absent.
func addPlatformCorpusEntries(tb testing.TB, _ string, m *AdversarialCorpusManifest) {
	tb.Helper()
	m.PlatformNotes = append(m.PlatformNotes, "windows forbids LF in filenames and POSIX chmod 0000; equivalent Unicode/ACL cases apply")
}
