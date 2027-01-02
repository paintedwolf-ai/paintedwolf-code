package portablepython

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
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
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
)

func TestPythonEchoProjectionCountsNewlyScreenedReferences(t *testing.T) {
	f := testsecret.New(t, "project", "session", "session")
	const label = "synthetic projection fixture"
	ref := f.Put(t, "projection", label, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	var echo secretcap.EchoScreen
	echo.Add(f.Resolve(t, map[string]any{"fixture": ref}))
	scr := runEvidenceScreen{echoScreener{&echo}, pythonevidence.TestSecretScreener{}}
	s := Service{}
	resp := ToolResponse{Stdout: label + " " + ref}
	s.screenResponseOutput(t.Context(), ToolRequest{}, &resp, pythonevidence.ViewerScope{}, "test", scr, nil)
	if resp.Stdout != ref+" "+ref || len(resp.UnresolvedPlaces) != 1 || resp.UnresolvedPlaces[0].Kind != "stdout" || resp.UnresolvedPlaces[0].Count != 2 {
		t.Fatal("final screened stream and reference count disagree")
	}
}

// Output can be cut anywhere, and a run has several screens. What is shown of a cut
// output begins the whole output as all of them show it, or a piece of a hidden
// text is left at its end.
func TestPythonOutputCutAnywhereSuitsEveryScreen(t *testing.T) {
	const filler = "plain words\nplain words\nplain words\nplain words\nplain words\n"
	const token = "ghp_" + "x7Kq2mB9vT4nW8sD1fG6hJ3kL5pZ0rY2cQ8e"
	// Each text holds something that one screen hides, apart from and across what
	// another one hides.
	managed := []string{"orchard gate seven east", "orchard gate " + token[:14], token[30:] + " orchard gate"}
	texts := []string{
		managed[0] + " and " + token,
		managed[1] + token[14:],
		token[:30] + managed[2],
		"https://reader:" + "orchard7731@files.example.test/a",
	}
	f := testsecret.New(t, "project", "session", "session")
	echo := &secretcap.EchoScreen{}
	for i, value := range managed {
		ref := f.Put(t, fmt.Sprintf("cut-%d", i), value, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
		echo.Add(f.Resolve(t, map[string]any{"fixture": ref}))
	}
	matcher, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "build matcher", err)
	host, err := pythonevidence.NewHostSecretScreener(matcher)
	testutil.FailErr(t, "build the stored-record screen", err)
	s := &Service{screener: host}
	all, ok := s.executionScreener(t.Context(), echo).(runEvidenceScreen)
	if !ok || len(all) < 2 {
		t.Fatalf("a run has %d screens, want several", len(all))
	}
	for i, screen := range all {
		if !slices.ContainsFunc(texts, func(text string) bool { _, hidden := screen.ScreenText(text); return hidden > 0 }) {
			t.Fatalf("screen %d (%T) hides nothing in these texts; add one that it hides", i, screen)
		}
	}
	for i, text := range texts {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			t.Parallel()
			raw := "first line\n" + text + " more\n" + filler
			whole, _ := all.ScreenText(raw)
			for cut := range len(raw) + 1 {
				resp := ToolResponse{Stdout: raw[:cut], StdoutCut: true, Stderr: raw[:cut], StderrCut: true}
				s.screenResponseOutput(t.Context(), ToolRequest{}, &resp, pythonevidence.ViewerScope{}, "test", all, nil)
				if !strings.HasPrefix(whole, resp.Stdout) || resp.Stderr != resp.Stdout {
					t.Fatalf("cut at %d: shown %q and %q, want a beginning of %q", cut, resp.Stdout, resp.Stderr, whole)
				}
				if cut == len(raw) && len(resp.Stdout) < len(whole)-len(filler) {
					t.Fatalf("a cut far past the hidden text shows only %q", resp.Stdout)
				}
			}
		})
	}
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
		Mode: pythonruntime.ModeCode,
		Code: "import requests, sys\nprint(requests.get(sys.argv[1], headers={'X-Fixture': sys.argv[2]}).text[::-1])",
		Args: []string{srv.URL + "/echo", ref},
		Caller: Caller{
			CallID:    "echo-screen",
			SessionID: "session",
			View:      "workspace",
			Actor:     "implement",
		},
		HTTP: authority,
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
