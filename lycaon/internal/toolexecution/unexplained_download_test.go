package toolexecution

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/pkgregistry"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

// familiarHosts says the chat has reached every host by its own dial.
type familiarHosts struct{ hosts map[string]evidence.Contact }

func (f familiarHosts) SessionContacts(string) map[string]evidence.Contact { return f.hosts }

func (familiarHosts) RecordContact(context.Context, string, string, evidence.Contact) error {
	return nil
}

// A launch reaches a package registry without a question only as the project's
// own dependency work. How else a download was started does not matter, nor
// what the chat has read or reached before.
func TestOnlyRecognizedWorkReachesARegistryWithoutAQuestion(t *testing.T) {
	registries, err := pkgregistry.Bundled()
	testutil.FailErr(t, "load registries", err)
	familiar := map[string]evidence.Contact{}
	for _, registry := range registries.Registries() {
		for _, host := range registry.Hosts {
			familiar[host] = evidence.ContactOwn
		}
	}
	launches := []struct {
		command, host string
		quiet         bool
	}{
		{"npm ci", "registry.npmjs.org", true},
		{"yarn", "registry.yarnpkg.com", true},
		{"npm --prefix web ci", "registry.npmjs.org", true},
		{"bash -lc 'npm ci'", "registry.npmjs.org", true},
		{"go test ./...", "proxy.golang.org", true},
		{"cargo build --locked", "index.crates.io", true},
		{"nice npx cowsay hello", "registry.npmjs.org", false},
		{"xargs npx cowsay", "registry.npmjs.org", false},
		{"bash -xc 'npx cowsay hello'", "registry.npmjs.org", false},
		{"make setup", "registry.npmjs.org", false},
		{"./setup.sh", "files.pythonhosted.org", false},
		{"bash", "registry.npmjs.org", false},
		{"npm ci", "pypi.org", false},
	}
	for _, launch := range launches {
		for _, posture := range []gate.Posture{gate.PostureLight, gate.PostureBalanced, gate.PostureStrict} {
			for name, read := range map[string]bool{"clean chat": false, "chat with foreign content": true} {
				t.Run(launch.command+"/"+launch.host+"/"+string(posture)+"/"+name, func(t *testing.T) {
					manager := &escapeCountingCheckpointManager{}
					executor := NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
					executor.Approvals.SetCheckpointManager(t.Context(), manager, nil)
					t.Cleanup(func() { _ = executor.Approvals.ReleaseEgressResolver(context.Background()) })
					executor.Network.SetPackageRegistries(registries)
					executor.Network.SetSessionHostLedger(familiarHosts{familiar})
					executor.Network.SetEgressPostureSource(func(string) gate.Posture { return posture })
					executor.Secrets.SetUntrustedIngestionSource(func(context.Context, string) (bool, error) { return read, nil })
					executor.Secrets.SetSecretExposureSource(func(context.Context, string) (bool, error) { return false, nil })

					tc := tools.ToolContext{
						Invocation: tools.Invocation{Contract: toolcontract.Contract{Capabilities: toolcontract.CapabilityPackageExecution}},
						Identity:   tools.InvocationIdentity{SessionID: "chat", ProjectID: "project", ToolCallID: "call"},
					}
					testutil.FailErr(t, "preflight", executor.Boundary.preflightPackageExecution(t.Context(), "command", "", map[string]any{"command": launch.command}, &tc))
					if tc.Files.PackageExecution != nil {
						t.Fatal("the case is a recognized package action")
					}
					executor.Network.resolveEgress(t.Context(), tools.CommandEgressIdentity(tc, "command", launch.command),
						egressproxy.Endpoint{Host: launch.host, Port: 443, Transport: egressproxy.TransportHTTPConnect}, nil)
					if asked := manager.count() > 0; asked == launch.quiet {
						t.Fatalf("asked = %v, want %v", asked, !launch.quiet)
					}
				})
			}
		}
	}
}
