package toolhost

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolprofiles"
)

func assertCommandRefusalDiagnostic(t *testing.T, stderr, command, subject, code string) {
	t.Helper()
	prefix, suffix := command+": "+subject+": ", " ["+code+"]\n"
	if !strings.HasPrefix(stderr, prefix) || !strings.HasSuffix(stderr, suffix) || strings.Count(stderr, "\n") != 1 || strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(stderr, prefix), suffix)) == "" {
		t.Fatalf("missing single-line command refusal %s for %s/%s: %q", code, command, subject, stderr)
	}
}

func TestBuildNativeRegistryConstructsSummarizeWithoutProviderServices(t *testing.T) {
	configtest.Overlay(t, map[config.Rel]string{
		config.NativeTools: "native:\n  meta:\n    - source_history\n",
	})
	nativeConfig, err := nativemanifest.Load()
	testutil.FailErr(t, "load native config", err)
	toolSchemas, err := extpacks.LoadEffectiveRegistrySchemas(extpackstest.StockCatalog(t))
	testutil.FailErr(t, "load tool schemas", err)
	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true}, []sandbox.ToolProfile{{
		ID: toolprofiles.DefaultToolProfileID, Tools: map[string]bool{"source_history": true},
	}})

	_, mutationTools, err := buildNativeRegistry(buildDeps{
		boundary: boundary, nativeConfig: nativeConfig, toolSchemas: toolSchemas,
	})
	testutil.FailErr(t, "build native registry", err)
	if mutationTools.Commands.owners.summarize == nil {
		t.Fatal("native summarize tool was not constructed")
	}
}
