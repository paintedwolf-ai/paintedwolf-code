package pythonevidence

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

func TestHTTPRecordsKeepPathAndRecipientThroughEveryHop(t *testing.T) {
	const first = "https://receiver.invalid/a%2Fb"
	const second = "https://next.invalid/path"
	raw := pythonadmission.HTTPRecord{URL: first + "?unknown=opaque", FinalURL: second + "?unknown=opaque#part", Redirects: []pythonadmission.HTTPRedirectHop{
		{FromURL: first + "?unknown=opaque", ToURL: second + "?unknown=opaque"},
	}}
	rec, n := ScreenHTTPRecord(nil, raw)
	if n != 4 || rec.URL != first || rec.FinalURL != second || rec.Redirects[0].FromURL != first || rec.Redirects[0].ToURL != second {
		t.Fatal("HTTP evidence did not retain the escaped path and origin alone")
	}
	if !strings.Contains(raw.Redirects[0].ToURL, "?") {
		t.Fatal("screen mutated the exchange in place")
	}
	adm := pythonadmission.AdmissionRecord{Family: pythonruntime.EffectHTTP, Target: pythonruntime.CanonicalTarget{RelPath: "/a%2Fb?unknown=opaque"}}
	adm.AuthoritativeTarget = adm.Target
	clean, n := ScreenAdmissionRecord(nil, adm)
	if n != 2 || clean.Target.RelPath != "/a%2Fb" || clean.Target != clean.AuthoritativeTarget {
		t.Fatal("target and authoritative target disagree with the HTTP receipt")
	}
	if out, n := ScreenURL(nil, "https://receiver.invalid/%"); out != "[REDACTED]" || n != 1 {
		t.Fatal("malformed record URL was retained")
	}
}
