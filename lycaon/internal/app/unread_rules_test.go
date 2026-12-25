package app

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/catalog"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// interruptedProjects is a project registry that can stop answering.
type interruptedProjects struct {
	project.Registry
	known *project.Project
	err   error
}

func (p *interruptedProjects) Get(context.Context, string) (*project.Project, error) {
	return p.known, p.err
}

// Whatever approval rules decide stays closed while the rules of the project's
// extensions cannot be read, and opens again with the first read that works.
func TestApprovalRulesThatCannotBeReadCloseWhatTheyDecide(t *testing.T) {
	root, projectDir := configlayout.FindModuleRoot(), t.TempDir()
	projects := &interruptedProjects{known: &project.Project{ID: "project-1", Roots: []project.Root{{Path: projectDir, IsPrimary: true}}}}
	stock := extpackstest.StockCatalog(t)
	rules := catalog.New(nil)
	t.Cleanup(rules.Stop)
	rules.Configure(root, stock, nil)
	rules.SetProjects(projects)
	rules.SetCatalogViewCache(catalogview.NewCache(root, nil))

	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "new approval store", err)
	neverAsk := true
	testutil.FailErr(t, "turn approvals off", store.PutGlobal(settings.ApprovalConfig{NeverAsk: &neverAsk}))

	runtime, err := toolhost.NewRuntime(toolhost.RuntimeConfig{ConfigRoot: root, Approvals: store, Catalog: stock})
	testutil.FailErr(t, "new tool host", err)
	runtime.Authority.SetApprovalRuleSource(&rules)
	t.Cleanup(func() {
		confine.SetEgressRuleEvaluator(nil)
		confine.SetEgressPostureResolver(nil)
		confine.SetApprovalsDisabledSource(nil)
		confine.SetEgressResolver(nil)
	})
	confine.SetEgressResolver(func(context.Context, confine.EgressCommand, egressproxy.Endpoint, *confine.EgressDetectionCitation) bool {
		return true
	})
	sources := settingstest.EmptySources()
	sources.ApprovalRules = &rules
	gate := settings.NewRuleApprovalGate(store, sources)
	bind := configuration.HostResourcePolicyBinder(store, &rules)

	refused := func(err error) bool {
		reject := toolrejection.AsToolReject(err)
		return reject != nil && reject.Code == policycode.PolicyRulesUnreadable
	}
	consumers := map[string]func() (open, closed bool){
		"action": func() (bool, bool) {
			res, err := gate.Evaluate(t.Context(), hitl.ProposedAction{
				Invocation: hitl.ActionInvocation{Tool: "command", Args: map[string]any{"command": "git push origin main"}},
				Scope:      hitl.ActionScope{ProjectID: "project-1", ProjectDir: projectDir},
			})
			return err == nil && !res.Denied, refused(err)
		},
		"write root": func() (bool, bool) {
			_, matched, err := runtime.Authority.WriteRootRule(t.Context(), "project-1", projectDir, t.TempDir())
			return err == nil && !matched, refused(err)
		},
		"connection": func() (bool, bool) {
			allowed := confine.DecideAttributedHTTPRequest(t.Context(), confine.EgressCommand{
				SessionID: "chat", ProjectID: "project-1", ProjectDir: projectDir,
			}, "api.example.com", "GET", "/")
			return allowed, !allowed
		},
		"host resource": func() (bool, bool) {
			decide, err := bind(t.Context(), hostresources.ProjectContext{ID: "project-1", Dir: projectDir})
			return err == nil && decide("local-db", "data").Access == hostresources.AccessAllow, refused(err)
		},
	}
	for name, ask := range consumers {
		t.Run(name, func(t *testing.T) {
			for _, outage := range []error{nil, errors.New("database is busy"), nil} {
				projects.err = outage
				open, closed := ask()
				if open == closed || open != (outage == nil) {
					t.Fatalf("with outage %v: open %t, closed %t", outage, open, closed)
				}
			}
		})
	}

	projects.err = project.ErrNotFound
	layers, err := rules.RuleLayers(t.Context(), "deleted")
	if err != nil || len(layers.Project) != 0 {
		t.Fatalf("a deleted project has no rules of its own: %+v, %v", layers, err)
	}
}
