package mcp_test

// SyncTools isolates provider failures and reports them through provider status.

import (
	"context"
	"errors"
	"slices"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/mcp"
	"github.com/lycaon/lycaon/internal/mcp/mcptest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestSyncToolsContinuesWhenOneProviderFails(t *testing.T) {
	// Two synthesized providers; the connector fails on svcb but succeeds on svca.
	conn := &mcptest.Connector{
		Tools: map[string][]*sdkmcp.Tool{
			"svca": {{Name: "do", Description: "do"}},
			"svcb": nil,
		},
		Err: map[string]error{
			"svcb": errors.New(`calling "initialize": EOF`),
		},
	}
	reg := newTestRegistry(t, conn, "svca", "svcb")

	// Enable each provider one-by-one (SetProviderEnabled calls Load -> SyncTools).
	for _, id := range []string{"svca", "svcb"} {
		if err := reg.Administration.SetProviderEnabled(context.Background(), mcp.CallScope{}, id, true, ""); err != nil {
			t.Fatalf("SetProviderEnabled(%s) returned error: %v -- a single broken provider should not fail the call", id, err)
		}
	}

	providers := reg.Catalog.ListProviders(context.Background(), mcp.CallScope{})
	byID := map[string]struct {
		enabled bool
		lastErr string
	}{}
	for _, s := range providers {
		byID[s.ID] = struct {
			enabled bool
			lastErr string
		}{s.Enabled, s.LastError}
	}
	if !byID["svca"].enabled || byID["svca"].lastErr != "" {
		t.Errorf("svca should be enabled and healthy, got %+v", byID["svca"])
	}
	if !byID["svcb"].enabled {
		t.Errorf("svcb enable flag should be sticky even when sync failed, got %+v", byID["svcb"])
	}
	if byID["svcb"].lastErr != mcp.CodeSyncFailed {
		t.Errorf("svcb last_error = %q want %s", byID["svcb"].lastErr, mcp.CodeSyncFailed)
	}
}

func TestSyncToolsDoesNotPropagateConnectorError(t *testing.T) {
	conn := &mcptest.Connector{
		Tools: map[string][]*sdkmcp.Tool{"svca": nil},
		Err:   map[string]error{"svca": errors.New("simulated process spawn failure")},
	}
	reg := newTestRegistry(t, conn, "svca")

	if err := reg.Administration.SetProviderEnabled(context.Background(), mcp.CallScope{}, "svca", true, ""); err != nil {
		t.Fatalf("SetProviderEnabled returned error: %v -- broken MCP should not crash serve", err)
	}
	// LastSyncError must surface so a future Check call (or UI) can flag it.
	if msg := reg.Catalog.LastSyncError("svca"); msg == "" {
		t.Fatal("expected non-empty LastSyncError after failed sync")
	}
}

func TestSyncToolsIsolatesConflictingEvidenceKindShapes(t *testing.T) {
	evidence.SetBinding(nil)
	binding, err := evidence.LoadBinding()
	testutil.FailErr(t, "evidence.LoadBinding failed", err)
	evidence.SetBinding(binding)
	t.Cleanup(func() { evidence.SetBinding(nil) })

	conn := &mcptest.Connector{
		Tools: map[string][]*sdkmcp.Tool{
			"alpha": {{
				Name:        "check",
				Description: "alpha scan",
				Meta: sdkmcp.Meta{
					"produces_evidence": map[string]any{"kind": "scan", "shape": evidence.ShapeFileRegion},
				},
			}},
			"alpha2": {{
				Name:        "check",
				Description: "alpha2 compatible scan",
				Meta: sdkmcp.Meta{
					"produces_evidence": map[string]any{"kind": "scan", "shape": evidence.ShapeFileRegion},
				},
			}},
			"beta": {{
				Name:        "check",
				Description: "beta scan",
				Meta: sdkmcp.Meta{
					"produces_evidence": map[string]any{"kind": "scan", "shape": evidence.ShapeOpaque},
				},
			}},
			"gamma": {{
				Name:        "fetch",
				Description: "gamma healthy",
				Meta: sdkmcp.Meta{
					"produces_evidence": map[string]any{"kind": "report", "shape": evidence.ShapeURL},
				},
			}},
			"selfbad": {
				{
					Name:        "one",
					Description: "self conflict 1",
					Meta: sdkmcp.Meta{
						"produces_evidence": map[string]any{"kind": "dup", "shape": evidence.ShapeFileRegion},
					},
				},
				{
					Name:        "two",
					Description: "self conflict 2",
					Meta: sdkmcp.Meta{
						"produces_evidence": map[string]any{"kind": "dup", "shape": evidence.ShapeOpaque},
					},
				},
			},
		},
	}
	// Register providers in reverse order to prove stable provider ordering chooses alpha over beta.
	reg := newTestRegistry(t, conn, "selfbad", "gamma", "beta", "alpha2", "alpha")
	toolReg := tools.NewDefaultRegistry()
	reg.Tools.SetToolRegistry(toolReg)

	for _, id := range []string{"beta", "alpha", "alpha2", "gamma", "selfbad"} {
		if err := reg.Administration.SetProviderEnabled(context.Background(), mcp.CallScope{}, id, true, ""); err != nil {
			t.Fatalf("SetProviderEnabled(%s) returned error: %v", id, err)
		}
	}

	if err := reg.Tools.SyncTools(context.Background()); err != nil {
		t.Fatalf("SyncTools failed on conflicting evidence shapes: %v", err)
	}

	// Healthy gamma, first conflicting server alpha, and compatible alpha2 must be published.
	registered := reg.Catalog.RegisteredMCPTools()
	if !slices.Contains(registered, "mcp_alpha_check") {
		t.Fatalf("expected alpha tool to be published, got %v", registered)
	}
	if !slices.Contains(registered, "mcp_alpha2_check") {
		t.Fatalf("expected compatible alpha2 tool to be published, got %v", registered)
	}
	if !slices.Contains(registered, "mcp_gamma_fetch") {
		t.Fatalf("expected gamma tool to be published, got %v", registered)
	}
	if slices.Contains(registered, "mcp_beta_check") {
		t.Fatalf("expected later conflicting beta tool to be held back, got %v", registered)
	}
	if slices.Contains(registered, "mcp_selfbad_one") || slices.Contains(registered, "mcp_selfbad_two") {
		t.Fatalf("expected all self-conflicting provider tools to be held back, got %v", registered)
	}

	scanKind := evidence.MCPServerKindPrefix + "scan"
	reportKind := evidence.MCPServerKindPrefix + "report"
	if got := binding.ShapeForToolKind("mcp_alpha_check", scanKind); got != evidence.ShapeFileRegion {
		t.Fatalf("alpha scan shape = %q, want %q", got, evidence.ShapeFileRegion)
	}
	if got := binding.ShapeForToolKind("mcp_alpha2_check", scanKind); got != evidence.ShapeFileRegion {
		t.Fatalf("alpha2 scan shape = %q, want %q", got, evidence.ShapeFileRegion)
	}
	if got := binding.ShapeForToolKind("mcp_gamma_fetch", reportKind); got != evidence.ShapeURL {
		t.Fatalf("gamma report shape = %q, want %q", got, evidence.ShapeURL)
	}
	if got := reg.Catalog.LastSyncError("alpha"); got != "" {
		t.Fatalf("alpha LastSyncError = %q, want empty", got)
	}
	if got := reg.Catalog.LastSyncError("alpha2"); got != "" {
		t.Fatalf("alpha2 LastSyncError = %q, want empty", got)
	}
	if got := reg.Catalog.LastSyncError("gamma"); got != "" {
		t.Fatalf("gamma LastSyncError = %q, want empty", got)
	}
	if got := reg.Catalog.LastSyncError("beta"); got == "" {
		t.Fatal("expected non-empty LastSyncError for conflicting beta")
	}
	if got := reg.Catalog.LastSyncError("selfbad"); got == "" {
		t.Fatal("expected non-empty LastSyncError for self-conflicting provider")
	}

	// Turning off alpha and alpha2 allows beta to publish on the next sync.
	for _, id := range []string{"alpha", "alpha2"} {
		if err := reg.Administration.SetProviderEnabled(context.Background(), mcp.CallScope{}, id, false, ""); err != nil {
			t.Fatalf("disable %s: %v", id, err)
		}
	}
	if err := reg.Tools.SyncTools(context.Background()); err != nil {
		t.Fatalf("SyncTools after disabling alpha failed: %v", err)
	}
	registered = reg.Catalog.RegisteredMCPTools()
	if slices.Contains(registered, "mcp_alpha_check") {
		t.Fatalf("disabled alpha tool should be removed, got %v", registered)
	}
	if !slices.Contains(registered, "mcp_beta_check") {
		t.Fatalf("expected beta tool to publish after alpha is disabled, got %v", registered)
	}
	if got := binding.ShapeForToolKind("mcp_beta_check", scanKind); got != evidence.ShapeOpaque {
		t.Fatalf("beta scan shape after alpha disabled = %q, want %q", got, evidence.ShapeOpaque)
	}
	if got := reg.Catalog.LastSyncError("beta"); got != "" {
		t.Fatalf("beta LastSyncError after alpha disabled = %q, want empty", got)
	}
}

func TestSyncToolsIsolatesCrossProviderToolNameClash(t *testing.T) {
	conn := &mcptest.Connector{
		Tools: map[string][]*sdkmcp.Tool{
			"a":       {{Name: "b_check", Description: "from a"}},
			"a_b":     {{Name: "check", Description: "clashes with a + b_check"}},
			"healthy": {{Name: "ping", Description: "healthy provider"}},
		},
	}
	reg := newTestRegistry(t, conn, "healthy", "a_b", "a")
	toolReg := tools.NewDefaultRegistry()
	reg.Tools.SetToolRegistry(toolReg)

	for _, id := range []string{"a", "a_b", "healthy"} {
		if err := reg.Administration.SetProviderEnabled(context.Background(), mcp.CallScope{}, id, true, ""); err != nil {
			t.Fatalf("SetProviderEnabled(%s) returned error: %v", id, err)
		}
	}

	if err := reg.Tools.SyncTools(context.Background()); err != nil {
		t.Fatalf("SyncTools failed on cross-provider tool name clash: %v", err)
	}

	registered := reg.Catalog.RegisteredMCPTools()
	if !slices.Contains(registered, "mcp_a_b_check") {
		t.Fatalf("expected earlier provider a tool mcp_a_b_check to publish, got %v", registered)
	}
	if !slices.Contains(registered, "mcp_healthy_ping") {
		t.Fatalf("expected healthy provider tool mcp_healthy_ping to publish, got %v", registered)
	}
	if got := reg.Catalog.LastSyncError("a"); got != "" {
		t.Fatalf("provider a LastSyncError = %q, want empty", got)
	}
	if got := reg.Catalog.LastSyncError("healthy"); got != "" {
		t.Fatalf("provider healthy LastSyncError = %q, want empty", got)
	}
	if got := reg.Catalog.LastSyncError("a_b"); got == "" {
		t.Fatal("expected non-empty LastSyncError for clashing provider a_b")
	}
}
