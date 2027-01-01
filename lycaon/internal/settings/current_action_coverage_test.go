package settings

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCurrentActionCoverageIsExactAndDirectional(t *testing.T) {
	dir := pathgrant.Canonical(t.TempDir())
	path := filepath.Join(dir, "Approved.txt")
	caseVariant := filepath.Join(dir, strings.ToLower("Approved.txt"))
	folds := confine.FoldsCase(dir)
	for _, tc := range []struct {
		name    string
		access  []pathgrant.Path
		target  gate.FileTarget
		covered bool
	}{
		{"read", []pathgrant.Path{{Path: path, Access: pathgrant.AccessRead}}, gate.FileTarget{Path: path, Mode: gate.ModeRead}, true},
		{"write", []pathgrant.Path{{Path: path, Access: pathgrant.AccessWrite}}, gate.FileTarget{Path: path, Mode: gate.ModeWrite}, true},
		{"write covers read", []pathgrant.Path{{Path: path, Access: pathgrant.AccessWrite}}, gate.FileTarget{Path: path, Mode: gate.ModeRead}, true},
		{"case variant write", []pathgrant.Path{{Path: path, Access: pathgrant.AccessWrite}}, gate.FileTarget{Path: caseVariant, Mode: gate.ModeWrite}, folds},
		{"case variant write covers read", []pathgrant.Path{{Path: path, Access: pathgrant.AccessWrite}}, gate.FileTarget{Path: caseVariant, Mode: gate.ModeRead}, folds},
		{"read refuses write", []pathgrant.Path{{Path: path, Access: pathgrant.AccessRead}}, gate.FileTarget{Path: path, Mode: gate.ModeWrite}, false},
		{"different path", []pathgrant.Path{{Path: path, Access: pathgrant.AccessWrite}}, gate.FileTarget{Path: path + ".other", Mode: gate.ModeWrite}, false},
		{"no tree authority", []pathgrant.Path{{Path: path, Access: pathgrant.AccessWrite, Tree: true}}, gate.FileTarget{Path: path, Mode: gate.ModeWrite}, false},
		{"folder read", []pathgrant.Path{{Path: dir, Access: pathgrant.AccessRead, Tree: true}}, gate.FileTarget{Path: dir, Mode: gate.ModeRead}, true},
		{"file in a folder read", []pathgrant.Path{{Path: dir, Access: pathgrant.AccessRead, Tree: true}}, gate.FileTarget{Path: path, Mode: gate.ModeRead}, true},
		{"folder read refuses write", []pathgrant.Path{{Path: dir, Access: pathgrant.AccessRead, Tree: true}}, gate.FileTarget{Path: path, Mode: gate.ModeWrite}, false},
		{"absent", nil, gate.FileTarget{Path: path, Mode: gate.ModeWrite}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			action := hitl.ProposedAction{Invocation: hitl.ActionInvocation{ApprovedFileAccess: tc.access}}
			if got := ladderGate(t).currentActionCoversTarget(action, &tc.target); got != tc.covered {
				t.Fatalf("exact action coverage = %v, want %v", got, tc.covered)
			}
		})
	}
}

// Authority for a folder the call names as its destination holds for the ordinary
// files the call creates in it, whether this call or a standing grant gave it. It
// holds for nothing that exists, that has its own reason, or that lies elsewhere.
func TestAuthorityForTheCallsFolderHoldsForNewOrdinaryFiles(t *testing.T) {
	approvals := ladderGate(t)
	for _, authority := range []string{"none", "this call", "standing"} {
		for _, declared := range []string{"nothing", "read", "written"} {
			for _, name := range []string{"report.txt", "below/report.txt", ".env", "../beside.txt"} {
				for _, exists := range []bool{false, true} {
					for _, change := range []hitl.FileChangeKind{hitl.FileContent, hitl.FileRemoval} {
						t.Run(fmt.Sprintf("%s/%s/%s/exists=%t/%s", authority, declared, name, exists, change), func(t *testing.T) {
							folder := filepath.Join(pathgrant.Canonical(t.TempDir()), "destination")
							file := filepath.Join(folder, filepath.FromSlash(name))
							testutil.FailErr(t, "create folders", os.MkdirAll(filepath.Join(folder, "below"), 0o755))
							if exists {
								testutil.FailErr(t, "write file", os.WriteFile(file, []byte("saved"), 0o600))
							}
							action := hitl.ProposedAction{Invocation: hitl.ActionInvocation{
								Tool: "capture_page", Files: []string{file},
								NativePathTargets: []hitl.NativePathTarget{{Path: file, Write: true, Change: change, Result: "prepared"}},
							}}
							if declared != "nothing" {
								action.Invocation.CallFiles = hitl.ActionInvocation{
									NativePathTargets: []hitl.NativePathTarget{{Path: folder, Write: declared == "written"}},
								}.ActionFiles()
							}
							access := pathgrant.Path{Path: folder, Access: pathgrant.AccessWrite}
							var standing []ApprovalGrant
							switch authority {
							case "this call":
								action.Invocation.ApprovedFileAccess = []pathgrant.Path{access}
							case "standing":
								standing = []ApprovalGrant{{Scope: hitl.ApprovalGrantScopeDevice, Category: ApprovalCategoryPath, Path: &access}}
							}
							ordinary := name == "report.txt" || name == "below/report.txt"
							want := authority != "none" && declared == "written" && ordinary && !exists && change == hitl.FileContent
							if got := approvals.fileAccessCoversTargets(standing, action); got != want {
								t.Errorf("covered = %t, want %t", got, want)
							}
						})
					}
				}
			}
		}
	}
}

func TestCurrentActionFileApprovalPreservesIndependentGates(t *testing.T) {
	approvals := ladderGate(t)
	path := pathgrant.Canonical(t.TempDir() + "/approved.txt")
	for _, tc := range []struct {
		name      string
		tool      string
		contained hitl.Contained
		layers    ApprovalRuleLayers
		want      api.ApprovalGate
	}{
		{name: "user rule", tool: "read", layers: ApprovalRuleLayers{Device: []ApprovalRule{{
			Category: ApprovalCategoryTool, Pattern: "read", Effect: ApprovalEffectAsk,
		}}}, want: api.GateUserRule},
		{name: "MCP", tool: "mcp_docs_search_docs", want: api.GateMCPUnleased},
		{name: "direct IP", tool: "read", contained: hitl.Contained{DirectIP: true}, want: api.GateUnobservedChannel},
		{name: "socket", tool: "read", contained: hitl.Contained{SocketCount: 1, SocketPathsDigest: "unapproved"}, want: api.GateUnobservedChannel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			action := hitl.ProposedAction{
				Invocation: hitl.ActionInvocation{Tool: tc.tool, Files: []string{path},
					ApprovedFileAccess: []pathgrant.Path{{Path: path, Access: pathgrant.AccessRead}}},
				Execution: hitl.ActionExecution{Contained: tc.contained},
			}
			facts, _, _ := approvals.factsForAction(action, ApprovalConfig{}, tc.layers)
			if !facts.FileLeased || facts.Leased || facts.LeasedExact || facts.ExecutionCapabilityLeased {
				t.Fatalf("file authority crossed gate boundaries: %+v", facts)
			}
			verdict, decision := gate.Evaluate(facts, gate.PostureStrict)
			if verdict != gate.Ask || !slices.Contains(decision.Gates(), tc.want) {
				t.Fatalf("file approval suppressed %s: %+v", tc.want, decision)
			}
		})
	}
}

func TestCurrentActionFileApprovalSelectsUncoveredStagedWrite(t *testing.T) {
	approvals := ladderGate(t)
	read := pathgrant.Canonical(t.TempDir() + "/source.sed")
	write := pathgrant.Canonical(t.TempDir() + "/output.txt")
	action := hitl.ProposedAction{Invocation: hitl.ActionInvocation{
		Tool: "command", Files: []string{read, write},
		NativePathTargets:  []hitl.NativePathTarget{{Path: read}, {Path: write, Write: true}},
		ApprovedFileAccess: []pathgrant.Path{{Path: read, Access: pathgrant.AccessRead}},
	}}
	facts, _, _ := approvals.factsForAction(action, ApprovalConfig{}, ApprovalRuleLayers{})
	if facts.FileLeased || facts.File == nil || facts.File.Path != write || facts.File.Mode != gate.ModeWrite {
		t.Fatalf("staged disclosure lost uncovered write: %+v", facts)
	}
	if approvals.fileAccessCoversTargets(nil, hitl.ProposedAction{}) {
		t.Fatal("absent file subjects became authority")
	}
}
