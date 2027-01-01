package curl

import (
	"context"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// The address check judges the path that the server receives, whether dot
// segments are resolved or kept.
func TestCurlChecksThePathItSends(t *testing.T) {
	var received, judged string
	server := fixedServer(t, func(_ http.ResponseWriter, r *http.Request) { received = r.RequestURI })
	h := newHarness(t)
	release := confine.SetEgressResolver(func(_ context.Context, _ confine.EgressCommand, ep egressproxy.Endpoint, _ *confine.EgressDetectionCitation) bool {
		judged = ep.RequestPath
		return true
	})
	t.Cleanup(func() { _ = release(context.Background()) })
	for _, c := range []struct{ path, sent, asIs string }{
		{"/static/../../data.txt?a=../b", "/data.txt?a=../b", "/static/../../data.txt?a=../b"},
		{"/a/./b/..", "/a/", "/a/./b/.."},
		{"/a//b/../c", "/a//c", "/a//b/../c"},
		{"/a/%2e%2e/b", "/a/%2e%2e/b", "/a/%2e%2e/b"},
		{"/a/b", "/a/b", "/a/b"},
	} {
		for _, form := range []struct {
			args []string
			want string
		}{{nil, c.sent}, {[]string{"--path-as-is"}, c.asIs}} {
			received, judged = "", ""
			r := h.curl(t.Context(), append(form.args, "-s", server.URL+c.path)...)
			wantPath, _, _ := strings.Cut(form.want, "?")
			if r.err != nil || received != form.want || judged != wantPath {
				t.Errorf("%v %s: sent %q, judged %q, want %q: %v", form.args, c.path, received, judged, form.want, r.err)
			}
		}
	}
}

func TestCurlRemoteNameWritesTheLastPathPart(t *testing.T) {
	server := fixedServer(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "content\n") })
	h := newHarness(t)
	r := h.curl(t.Context(), "-sO", server.URL+"/files/report.txt?version=2#top")
	if r.err != nil || r.stdout != "" || h.read("report.txt") != "content\n" {
		t.Fatalf("-O: %+v %v stdout %q", r.result, r.err, r.stdout)
	}
	if len(r.review.PathTargets) != 1 || !r.review.PathTargets[0].Write || r.review.PathTargets[0].Path != "report.txt" {
		t.Fatalf("-O is not reviewed as a write: %+v", r.review.PathTargets)
	}
	before, err := os.ReadDir(h.root)
	testutil.FailErr(t, "list folder", err)
	for _, words := range [][]string{
		{"-O", server.URL}, {"-O", server.URL + "/files/"}, {"-O", "--path-as-is", server.URL + "/files/.."}, {"-O", "-o", "named", server.URL + "/files/report.txt"},
	} {
		if reject := toolrejection.AsToolReject(h.curl(t.Context(), words...).err); reject == nil || reject.Code != policycode.CommandOperandInvalid {
			t.Errorf("%v was not refused", words)
		}
	}
	after, err := os.ReadDir(h.root)
	testutil.FailErr(t, "list folder", err)
	if len(after) != len(before) {
		t.Fatalf("refused forms wrote files: %v", after)
	}
}

func TestCurlRefererLiteralFormsAndRedirectLimit(t *testing.T) {
	h := newHarness(t)
	h.write("note.txt", "file content")
	server := fixedServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/two":
			http.Redirect(w, r, "/one", http.StatusFound)
		case "/one":
			http.Redirect(w, r, "/end", http.StatusFound)
		default:
			_, _ = io.WriteString(w, r.Referer()+"|"+r.FormValue("note"))
		}
	})
	for _, c := range []struct {
		stdout string
		status int
		args   []string
	}{
		{"https://docs.example.test/|", 0, []string{"-e", "https://docs.example.test/", "/end"}},
		{"|@note.txt", 0, []string{"--form-string", "note=@note.txt", "/end"}},
		{"|", 0, []string{"-g", "--no-progress-meter", "/end"}},
		{"|", 0, []string{"-L", "--max-redirs", "2", "/two"}},
		{"|", 0, []string{"-L", "--max-redirs", "50", "/two"}},
		{"", 47, []string{"-L", "--max-redirs", "1", "/two"}},
	} {
		args := append([]string{"-s"}, c.args...)
		args[len(args)-1] = server.URL + args[len(args)-1]
		if r := h.curl(t.Context(), args...); r.result.Status != c.status || r.stdout != c.stdout {
			t.Errorf("%v: status %d stdout %q: %v", c.args, r.result.Status, r.stdout, r.err)
		}
	}
	for _, words := range [][]string{{"--max-redirs", "0"}, {"--max-redirs", "-1"}, {"-e", "https://docs.example.test/;auto"}, {"--form-string", "note"}} {
		if reject := toolrejection.AsToolReject(h.curl(t.Context(), append(words, server.URL)...).err); reject == nil || reject.Code != policycode.CommandOperandInvalid {
			t.Errorf("%v was not refused", words)
		}
	}
}
