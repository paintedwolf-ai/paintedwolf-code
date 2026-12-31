package gitrelations

import (
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCommitFilesAndStatusViewUnavailableBeforeRepoAbsent(t *testing.T) {
	nonRepo := t.TempDir()
	reader := NewReader(Config{
		RootID:          "r",
		RootDir:         nonRepo,
		ViewUnavailable: true,
	})

	files, gaps, err := reader.CommitFiles(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "CommitFiles with ViewUnavailable", err)
	if len(files) != 0 || len(gaps) != 1 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable || gaps[0].Subject != "r" {
		t.Fatalf("CommitFiles(ViewUnavailable on non-repo) = %v, gaps=%+v, want ReasonLedgerUnavailable gap", files, gaps)
	}

	status, gaps, err := reader.Status(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "Status with ViewUnavailable", err)
	if len(status) != 0 || len(gaps) != 1 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable || gaps[0].Subject != "r" {
		t.Fatalf("Status(ViewUnavailable on non-repo) = %v, gaps=%+v, want ReasonLedgerUnavailable gap", status, gaps)
	}
}

func TestParseNumstatZRejectsDamagedCounts(t *testing.T) {
	valid, malformed := parseNumstatZ([]byte("12\t3\ta.go\x00-\t-\tbin.dat\x00"))
	if malformed {
		t.Fatal("valid numstat output reported as malformed")
	}
	if valid["a.go"].binary || valid["a.go"].added != 12 || valid["a.go"].deleted != 3 {
		t.Fatalf("a.go numstat = %+v, want added=12 deleted=3", valid["a.go"])
	}
	if !valid["bin.dat"].binary {
		t.Fatalf("bin.dat numstat = %+v, want binary=true", valid["bin.dat"])
	}

	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"non-integer added", []byte("abc\t1\ta.go\x00")},
		{"non-integer deleted", []byte("1\txyz\ta.go\x00")},
		{"negative count", []byte("-2\t1\ta.go\x00")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, malformed := parseNumstatZ(tc.raw); !malformed {
				t.Fatalf("parseNumstatZ(%q) malformed=false, want true", tc.raw)
			}
		})
	}
}
