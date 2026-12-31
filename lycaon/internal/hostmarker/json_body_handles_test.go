package hostmarker

import "testing"

func TestSplitToolJSONBodyKeepsEveryEvidenceHandle(t *testing.T) {
	t.Parallel()
	if got := FormatEvidenceCoverage("a b.go", 2, 3); got != `"a b.go":2-3` {
		t.Fatalf("FormatEvidenceCoverage = %q, want %q", got, `"a b.go":2-3`)
	}
	if got := FormatRecordCoverage("scan_findings", "scan-1/fp-1"); got != "scan_findings/scan-1/fp-1" {
		t.Fatalf("FormatRecordCoverage = %q, want %q", got, "scan_findings/scan-1/fp-1")
	}
	for _, bad := range [][2]string{{"", "scan-1"}, {"scan_findings", ""}, {"scan_findings", "scan-1 fp-1"}, {"scan_findings", "scan-1]"}} {
		if got := FormatRecordCoverage(bad[0], bad[1]); got != "" {
			t.Fatalf("FormatRecordCoverage(%q, %q) = %q, want empty", bad[0], bad[1], got)
		}
	}

	const wantBody = `{"status":0}`
	for name, tc := range map[string]struct {
		content    string
		wantPrefix string
	}{
		"one": {
			content:    "[read#1]\n" + wantBody,
			wantPrefix: "[read#1]\n",
		},
		"many": {
			content:    "[read#1]\n[read#2]\n" + wantBody,
			wantPrefix: "[read#1]\n[read#2]\n",
		},
		"lines and a record": {
			content: "[read#1 " + FormatEvidenceCoverage("a b.go", 2, 3) + "]\n[scan#1 " +
				FormatRecordCoverage("scan_findings", "scan-1/fp-1") + "]\n[command#1]\n" + wantBody,
			wantPrefix: "[read#1 \"a b.go\":2-3]\n[scan#1 scan_findings/scan-1/fp-1]\n[command#1]\n",
		},
	} {
		prefix, body, _, ok := SplitToolJSONBody(tc.content)
		if !ok || body != wantBody {
			t.Fatalf("%s: body = %q, ok = %v", name, body, ok)
		}
		if prefix != tc.wantPrefix {
			t.Fatalf("%s: prefix = %q, want %q", name, prefix, tc.wantPrefix)
		}
	}
}
