package portablepython

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testsecret"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/bundledpython"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
)

func TestPythonEchoProjectionCountsNewlyScreenedReferences(t *testing.T) {
	f := testsecret.New(t, "project", "session", "session")
	const label = "synthetic projection fixture"
	ref := f.Put(t, "projection", label, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	var echo secretcap.EchoScreen
	echo.Add(f.Resolve(t, map[string]any{"fixture": ref}))
	scr := runEvidenceScreen{&echo, pythonevidence.TestSecretScreener{}}
	s := Service{}
	resp := ToolResponse{Stdout: label + " " + ref}
	s.screenResponseOutput(t.Context(), ToolRequest{}, &resp, pythonevidence.ViewerScope{}, "test", scr, nil)
	if resp.Stdout != ref+" "+ref || len(resp.UnresolvedPlaces) != 1 || resp.UnresolvedPlaces[0].Kind != "stdout" || resp.UnresolvedPlaces[0].Count != 2 {
		t.Fatal("final screened stream and reference count disagree")
	}
}

// Output that stopped at the capture limit can end inside a secret.
func TestPythonOutputCutInsideASecretKeepsNoPieceOfIt(t *testing.T) {
	f := testsecret.New(t, "project", "session", "session")
	const managed, before = "synthetic projection fixture", "first line\n"
	ref := f.Put(t, "projection", managed, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	var echo secretcap.EchoScreen
	echo.Add(f.Resolve(t, map[string]any{"fixture": ref}))
	scr := runEvidenceScreen{&echo, pythonevidence.TestSecretScreener{}}
	for name, secret := range map[string]string{"managed": managed, "shaped": "ghp_" + "x7Kq2mB9vT4nW8sD1fG6hJ3kL5pZ0rY2cQ8e", "url": "https://reader:orchard7731@files.example.test/a"} {
		t.Run(name, func(t *testing.T) {
			text := before + secret[:len(secret)*2/3]
			resp := ToolResponse{Stdout: text, StdoutCut: true, Stderr: text, StderrCut: true}
			(&Service{}).screenResponseOutput(t.Context(), ToolRequest{}, &resp, pythonevidence.ViewerScope{}, "test", scr, nil)
			for _, shown := range []string{resp.Stdout, resp.Stderr} {
				if !strings.HasPrefix(before, shown) || !strings.HasPrefix(shown, "first") {
					t.Fatalf("shown %q, want what came before the secret", shown)
				}
			}
		})
	}
}

// Where one screen stops must not split a whole secret that the other one finds.
func TestPythonOutputCutNeverSplitsAWholeSecret(t *testing.T) {
	f := testsecret.New(t, "project", "session", "session")
	const before = "first line\n"
	// The value ends in the start of a token, which the cut left unfinished.
	const managed = "orchard gate ghp_x7Kq2mB9vT4nW8"
	ref := f.Put(t, "split", managed, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	var echo secretcap.EchoScreen
	echo.Add(f.Resolve(t, map[string]any{"fixture": ref}))
	scr := runEvidenceScreen{&echo, pythonevidence.TestSecretScreener{}}
	resp := ToolResponse{Stdout: before + managed, StdoutCut: true}
	(&Service{}).screenResponseOutput(t.Context(), ToolRequest{}, &resp, pythonevidence.ViewerScope{}, "test", scr, nil)
	if !strings.HasPrefix(resp.Stdout, "first") {
		t.Fatalf("shown %q, want what came before the secret", resp.Stdout)
	}
	exposure.Absent(t, resp.Stdout, "orchard")
}

// The inline part of a long output is its start and its end, cut at whole
// characters.
func TestInlinePythonOutputKeepsStartAndEnd(t *testing.T) {
	const budget = 15
	s := Service{inlineBudget: budget}
	for _, c := range []struct{ text, want string }{
		{"first1 and more, last1", "first1… last1"},
		{"first界 and more 界last", "first…last"},
		{"fir界 and more 界las", "fir界…界las"},
		{"123456789012345", "123456789012345"},
	} {
		resp := ToolResponse{Stdout: c.text, Stderr: c.text}
		s.screenResponseOutput(t.Context(), ToolRequest{}, &resp, pythonevidence.ViewerScope{}, "test", pythonevidence.TestSecretScreener{}, nil)
		if resp.Stdout != c.want || resp.Stderr != c.want || resp.StdoutTruncated != (c.want != c.text) || resp.StderrTruncated != (c.want != c.text) {
			t.Fatalf("%q shows stdout %q stderr %q, truncated %v %v", c.text, resp.Stdout, resp.Stderr, resp.StdoutTruncated, resp.StderrTruncated)
		}
	}
}

func TestExecuteToolScreensEchoedSecretInOutput(t *testing.T) {
	svc, err := NewService(t.Context(), ServiceConfig{
		ImageDir:    bundledpython.ImageDir(t),
		ScratchRoot: t.TempDir(),
	})
	testutil.FailErr(t, "new portablepython service", err)
	t.Cleanup(func() { _ = svc.Close(context.Background()) })

	const value = "fixture-echoed-secret-value"
	f := testsecret.New(t, "project", "session", "session")
	ref := f.Put(t, "fixture", value, secretcap.ScopeChat, secretcap.OriginGenerated).Reference

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := []byte(r.Header.Get("X-Fixture"))
		for i, j := 0, len(raw)-1; i < j; i, j = i+1, j-1 {
			raw[i], raw[j] = raw[j], raw[i]
		}
		_, _ = w.Write(raw)
	}))
	defer srv.Close()

	authority := pyhttpfixture.Authority(t, srv)
	authority.Tool.Identity.ProjectID, authority.Tool.Identity.SessionID = "project", "session"
	authority.Tool.Identity.ToolCallID = "echo-screen"
	matcher, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "build matcher", err)
	matcher.SetFingerprinter(f.Fingerprinter)
	authority.Deps.SecretMatcher = matcher
	authority.Deps.SecretAsk = func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
		return secretmatch.Resolution{Decision: secretmatch.SendUnchanged}, nil
	}
	authority.Deps.ResolveSecrets = f.Service.Resolve

	resp, err := svc.ExecuteTool(t.Context(), ToolRequest{
		Mode:      pythonruntime.ModeCode,
		Code:      "import requests, sys\nprint(requests.get(sys.argv[1], headers={'X-Fixture': sys.argv[2]}).text[::-1])",
		Args:      []string{srv.URL + "/echo", ref},
		CallID:    "echo-screen",
		SessionID: "session",
		View:      "workspace",
		Actor:     "implement",
		HTTP:      authority,
		Policy: func(context.Context, pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
			return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}
		},
	})
	testutil.FailErr(t, "execute echoed secret request", err)
	if !resp.CleanCompletion || resp.ExitCode != 0 || resp.Stop != nil {
		t.Fatalf("unexpected run outcome: exit=%d clean=%v stop=%+v stderr=%q", resp.ExitCode, resp.CleanCompletion, resp.Stop, resp.Stderr)
	}
	if strings.Contains(resp.Stdout, value) || strings.TrimSpace(resp.Stdout) != ref {
		t.Fatalf("stdout = %q, want reference %q without secret value", resp.Stdout, ref)
	}
	if resp.RedactedCount < 1 || len(resp.UnresolvedPlaces) != 1 || resp.UnresolvedPlaces[0].Kind != pythonruntime.ReferencePlaceStdout || resp.UnresolvedPlaces[0].Count != 1 {
		t.Fatalf("unexpected screening summary: redacted=%d places=%+v", resp.RedactedCount, resp.UnresolvedPlaces)
	}
}
