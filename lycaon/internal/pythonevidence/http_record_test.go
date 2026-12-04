package pythonevidence

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHTTPRecordsKeepPathAndRecipientThroughEveryHop(t *testing.T) {
	const first = "https://receiver.invalid/a%2Fb"
	const second = "https://next.invalid/path/{{paintedwolf-secret:8f9c0026-83eb-4640-b7de-877749266c1c}}"
	raw := pythonadmission.HTTPRecord{Method: "invented-method", URL: first + "?unknown=opaque", FinalURL: second + "?unknown=opaque#part", Redirects: []pythonadmission.HTTPRedirectHop{
		{FromURL: first + "?unknown=opaque", ToURL: second + "?unknown=opaque"},
	}}
	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	testutil.FailErr(t, "build bundled matcher", err)
	host, err := NewHostSecretScreener(matcher)
	testutil.FailErr(t, "initialize record screener", err)
	for _, screen := range []SecretScreener{host, TestSecretScreener{}} {
		rec, n := ScreenHTTPRecord(screen, raw)
		if n != 4 || rec.Method != "unknown" || rec.URL != first || rec.FinalURL != second || rec.Redirects[0].FromURL != first || rec.Redirects[0].ToURL != second {
			t.Fatal("HTTP evidence did not retain the escaped path and origin alone")
		}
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
	if out, n := ScreenURL(nil, "https://receiver.invalid/%"); out != "https://receiver.invalid/%25" || n != 1 {
		t.Fatal("a literal percent byte was not safely represented in the record")
	}
}
