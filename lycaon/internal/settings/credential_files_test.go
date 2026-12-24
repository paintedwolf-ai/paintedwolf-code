package settings_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every reader of the credential-file catalog gives one answer for a name, in
// any letter case: reading and writing ask, and the content counts as secret.
// A public file beside it does none of that.
func TestEveryCredentialFileNameIsJudgedAlike(t *testing.T) {
	t.Parallel()
	locations, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load bundled catalog", err)
	store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
	testutil.FailErr(t, "open approval store", err)
	sources := settingstest.EmptySources()
	sources.Locations = locations
	gate := settings.NewRuleApprovalGate(store, sources)
	project := t.TempDir()

	asks := func(name string, write bool) bool {
		path := filepath.Join(project, "deploy", name)
		result, err := gate.Evaluate(context.Background(), hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "file", Files: []string{path},
				NativePathTargets: []hitl.NativePathTarget{{Path: path, Write: write}},
			},
			Scope: hitl.ActionScope{ProjectDir: project, ProjectID: "project", SessionID: "session"},
		})
		testutil.FailErr(t, "evaluate "+name, err)
		return result != nil && result.Decision != nil
	}
	for _, group := range []protectedpath.CredentialGroup{protectedpath.PrivateKeys, protectedpath.Credentials} {
		globs, err := protectedpath.CredentialNames(group)
		testutil.FailErr(t, "names of "+string(group), err)
		for _, glob := range globs {
			name := strings.ReplaceAll(glob, "*", "prod")
			for file, credential := range map[string]bool{
				name: true, strings.ToUpper(name): true,
				name + ".example": false, strings.ToUpper(name + ".example"): false,
				"certifi/cacert.pem": false, "Certifi/CACERT.pem": false, "other/cacert.pem": true,
			} {
				read, write, secret := asks(file, false), asks(file, true), protectedpath.IsCredentialFile("deploy/"+file)
				if read != credential || write != credential || secret != credential {
					t.Errorf("%s: read asks %t, write asks %t, content is secret %t; want %t for all", file, read, write, secret, credential)
				}
			}
		}
	}
}
