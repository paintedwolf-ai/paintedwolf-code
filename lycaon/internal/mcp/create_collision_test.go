package mcp_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/mcp"
	"github.com/lycaon/lycaon/internal/mcp/mcptest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func newCreateRegistry(t *testing.T, distroYAML, globalPath string) *mcp.Runtime {
	t.Helper()
	stageDistro(t, distroYAML)
	reg, err := mcp.NewRuntime(mcp.RuntimeOptions{
		GlobalOverridePath: globalPath,
		Connector:          &mcptest.Connector{},
	})
	testutil.FailErr(t, "NewRuntime", err)
	reg.Tools.SetToolRegistry(tools.NewDefaultRegistry())
	testutil.FailErr(t, "Load", reg.Catalog.Load(context.Background()))
	return reg
}

// A rejected row already claims its id: creating over it would silently replace
// the refused overlay row and leave two rows with the same id in the catalog view.
func TestCreateProviderRejectsIDClaimedByRejectedRow(t *testing.T) {
	globalPath := filepath.Join(t.TempDir(), "mcp.yaml")
	testutil.FailErr(t, "seed user overlay", os.WriteFile(globalPath, []byte(`providers:
  - id: team
    url: http://intel.example/mcp
    enabled: true
`), 0o600))
	reg := newCreateRegistry(t, "providers: []\n", globalPath)

	rejected := false
	for _, row := range reg.Catalog.ListProviders(context.Background(), mcp.CallScope{}) {
		if row.ID == "team" && row.Status == api.McpStatusRejected {
			rejected = true
		}
	}
	if !rejected {
		t.Fatalf("fixture must produce a rejected team row: %+v", reg.Catalog.ListProviders(context.Background(), mcp.CallScope{}))
	}

	_, err := reg.Administration.CreateProvider(context.Background(), mcp.CallScope{}, api.CreateMcpProviderRequest{
		Source: "custom",
		ID:     "team",
		URL:    "http://127.0.0.1:8765/mcp",
	}, "")
	if !mcp.IsAdminCode(err, mcp.RejectDuplicateID) {
		t.Fatalf("create over a rejected id must collide, got %v", err)
	}

	data, readErr := os.ReadFile(globalPath)
	testutil.FailErr(t, "read overlay", readErr)
	if !strings.Contains(string(data), "http://intel.example/mcp") {
		t.Fatalf("existing overlay row was clobbered: %s", data)
	}
}

// A create the catalog merge refuses must leave nothing behind, so the corrected
// retry is not blocked by the id the failed attempt would otherwise claim.
func TestCreateProviderRollsBackRejectedWrite(t *testing.T) {
	globalPath := filepath.Join(t.TempDir(), "mcp.yaml")
	projectDir := t.TempDir()
	reg := newCreateRegistry(t, "providers: []\n", globalPath)
	reg.Catalog.SetProjectOverlayGate(func(context.Context, string) bool { return true })

	// A project-scoped remote HTTPS create passes overlayFromCreate, writes the
	// project overlay, and is then refused by catalog merge, exercising rollback.
	_, err := reg.Administration.CreateProvider(context.Background(), mcp.CallScope{ProjectDir: projectDir}, api.CreateMcpProviderRequest{
		Source: "custom",
		ID:     "team",
		URL:    "https://intel.example/mcp",
	}, projectDir)
	if !mcp.IsAdminCode(err, mcp.RejectProjectRemoteForbidden) {
		t.Fatalf("project remote create must be refused post-write, got %v", err)
	}
	for _, row := range reg.Catalog.ListProviders(context.Background(), mcp.CallScope{ProjectDir: projectDir}) {
		if row.ID == "team" {
			t.Fatalf("refused create left a row behind: %+v", row)
		}
	}
	projectOverlayPath := filepath.Join(projectDir, ".paintedwolf", "mcp.yaml")
	if data, readErr := os.ReadFile(projectOverlayPath); readErr == nil && strings.Contains(string(data), "team") {
		t.Fatalf("refused create left a project overlay row on disk: %s", data)
	}

	row, err := reg.Administration.CreateProvider(context.Background(), mcp.CallScope{}, api.CreateMcpProviderRequest{
		Source: "custom",
		ID:     "team",
		URL:    "https://intel.example/mcp",
	}, "")
	testutil.FailErr(t, "retry create", err)
	if row.ID != "team" || row.URL != "https://intel.example/mcp" {
		t.Fatalf("corrected retry must succeed: %+v", row)
	}
}
