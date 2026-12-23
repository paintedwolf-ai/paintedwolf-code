package workercompletion_test

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
)

var (
	workerTestPipelineOnce sync.Once
	workerTestPipeline     *oar.GuardPipeline
	workerTestPipelineErr  error
)

func workerTestOARPipeline(t *testing.T) *oar.GuardPipeline {
	t.Helper()
	workerTestPipelineOnce.Do(func() {
		root := testpath.ModuleRoot()
		profile := filepath.Join(root, "config", "packs", "painted-wolf", "platform", "host", "anchors", "oar-profile.yaml")
		if err := anchorcatalog.InstallBundled(); err != nil {
			workerTestPipelineErr = err
			return
		}
		rawDecl, err := os.ReadFile(profile)
		if err != nil {
			workerTestPipelineErr = err
			return
		}
		declaration, err := oar.ParseEngineDeclaration(rawDecl)
		if err != nil {
			workerTestPipelineErr = err
			return
		}
		if err := oar.InstallEngineDeclaration(declaration); err != nil {
			workerTestPipelineErr = err
			return
		}
		schemaDir := filepath.Join(filepath.Dir(root), "schemas")
		loader, err := oar.NewLoader(schemaDir)
		if err != nil {
			workerTestPipelineErr = err
			return
		}
		rs, err := loader.LoadEffectivePolicy()
		if err != nil {
			workerTestPipelineErr = err
			return
		}
		p := oar.NewGuardPipeline(rs, loader, oar.NewCounterStore())
		p.EnableAnchor(oar.AnchorWorkerReportCheck)
		workerTestPipeline = p
	})
	if workerTestPipeline == nil {
		testutil.FailErr(t, "worker test OAR pipeline", workerTestPipelineErr)
	}
	return workerTestPipeline
}

func withWorkerPipeline(t *testing.T, in workercompletion.WorkerSummaryEvalInput) workercompletion.WorkerSummaryEvalInput {
	t.Helper()
	in.Pipeline = workerTestOARPipeline(t)
	return in
}
