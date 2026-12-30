package providerboundary

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

func evalIdentityFixture(t *testing.T, files map[string]string) []invariants.Finding {
	t.Helper()
	dir := t.TempDir()
	all := map[string]string{
		"lycaon/cmd/stub/stub.go": "package stub\n",
		"lycaon/config/stub.go":   "package config\n",
		"lycaon/pkg/stub/stub.go": "package stub\n",
		"lycaon/test/stub.go":     "package test\n",
	}
	for rel, body := range files {
		all[rel] = body
	}
	for rel, body := range all {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		contractcheck.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(path), 0o755))
		contractcheck.FailErr(t, "write "+rel, os.WriteFile(path, []byte(body), 0o600))
	}
	res := invariants.Evaluate(invariants.LoadFixture(dir), invariants.Invariant{
		Name:    "provider-identity-flow",
		Claim:   "Go code outside declared provider adapters does not branch on provider identity strings.",
		Anchors: []invariants.Anchor{invariants.Dir("lycaon/internal/svc")},
		Check:   checkGoIdentityReads,
	})
	if res.Err != nil {
		t.Fatalf("Evaluate: %v", res.Err)
	}
	return res.Violations
}

func TestIdentityFlowFollowsLongReverseCallChain(t *testing.T) {
	t.Parallel()
	viols := evalIdentityFixture(t, map[string]string{
		"lycaon/go.mod": "module github.com/lycaon/lycaon\n\ngo 1.26\n",
		"lycaon/internal/svc/chain.go": `package svc

type Req struct {
	ProviderID string
}

// Declared in reverse call order so each fixed-point round advances one hop.
func hop6(s string) bool { return s == "anthropic" }
func hop5(s string) bool { return hop6(s) }
func hop4(s string) bool { return hop5(s) }
func hop3(s string) bool { return hop4(s) }
func hop2(s string) bool { return hop3(s) }
func hop1(r Req) bool    { return hop2(r.ProviderID) }
`,
	})
	if len(viols) == 0 {
		t.Fatal("expected provider identity violation at end of 6-hop reverse call chain, got none")
	}
	found := false
	for _, v := range viols {
		if strings.Contains(v.String(), "anthropic") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected violation naming literal \"anthropic\", got: %+v", viols)
	}
}

func TestIdentityFlowKeepsProviderReturnAlongsidePassthroughParam(t *testing.T) {
	t.Parallel()
	viols := evalIdentityFixture(t, map[string]string{
		"lycaon/go.mod": "module github.com/lycaon/lycaon\n\ngo 1.26\n",
		"lycaon/internal/svc/mixed.go": `package svc

import "strings"

type Req struct {
	ProviderID string
}

func chooseProvider(override string, r Req) string {
	if override != "" {
		return override
	}
	return r.ProviderID
}

func trimOnly(s string) string {
	return strings.TrimSpace(s)
}

func caller(r Req) bool {
	// Untainted argument into mixed helper still can receive r.ProviderID.
	a := chooseProvider("default", r) == "anthropic"
	// Pure passthrough helper with untainted argument must stay clean.
	b := trimOnly("plain") == "openai"
	// Keep trimOnly tainted on another call site to verify no cross-caller leak.
	_ = trimOnly(r.ProviderID)
	return a || b
}
`,
	})
	var gotAnthropic, gotOpenAI bool
	for _, v := range viols {
		if strings.Contains(v.String(), "anthropic") {
			gotAnthropic = true
		}
		if strings.Contains(v.String(), "openai") {
			gotOpenAI = true
		}
	}
	if !gotAnthropic {
		t.Fatalf("expected violation for mixed passthrough+provider return (\"anthropic\"), got: %+v", viols)
	}
	if gotOpenAI {
		t.Fatalf("unexpected false positive on pure passthrough helper with untainted argument: %+v", viols)
	}
}
