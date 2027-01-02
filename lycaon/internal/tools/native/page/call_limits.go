package page

import (
	"errors"

	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// limitToCall holds an open page to what the current call may reach.
func limitToCall(held *browser.HeldPage, tctx tools.ToolContext) {
	held.SetLoopbackPolicy(loopbackPolicy(tctx))
	held.SetAdmitFile(admitFile(tctx))
}

// admitFile keeps a project file from the page that a path rule closes, and
// puts it on the call's result.
func admitFile(tctx tools.ToolContext) browser.AdmitFile {
	return func(path string) error {
		err := projectpaths.AdmitRuledRead(tctx, path)
		var ruled *projectpaths.PathRuleError
		if errors.As(err, &ruled) {
			projectpaths.RecordLeftOut(tctx.Effects.Out, ruled)
		}
		return err
	}
}
