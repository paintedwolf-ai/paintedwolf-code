package security

import (
	"bytes"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/secretharvest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
)

type capabilityAuthority struct {
	service *secretcap.Service
	calls   int
	observe func()
}

func (a *capabilityAuthority) SetSecretResolver(service *secretcap.Service) {
	a.service = service
	a.calls++
	if a.observe != nil {
		a.observe()
	}
}

func TestCapabilityBootstrapRegistersScreenedDurableSecretsOnce(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	database := testdbfixture.Open(t, "capabilities.db")
	testdbseed.InsertSession(t, database, "root-1", testdbseed.DefaultProjectID)
	fp, err := secretmatch.NewFingerprinter(bytes.Repeat([]byte{0x31}, 32))
	testutil.FailErr(t, "create secret fingerprinter", err)
	runtime := New(t.Context(), database, nil, nil, nil)
	runtime.Fingerprinter, runtime.Harvest = fp, secretharvest.NewRuntime(fp)
	registry, authority := tools.NewDefaultRegistry(), &capabilityAuthority{}
	testutil.FailErr(t, "bootstrap secret capabilities", runtime.BuildCapabilities(registry, authority))
	for _, name := range []string{native.SecretGenerateTool, native.SecretListTool, native.SecretRevokeTool} {
		if _, ok := registry.Definition(name); !ok {
			t.Fatalf("capability tool %s was not registered", name)
		}
	}
	metadata, err := authority.service.Generate(t.Context(), secretcap.GenerateRequest{ProjectID: testdbseed.DefaultProjectID, ChatSessionID: "root-1", SessionID: "root-1", OperationID: "generate-1", Name: "registry token", Purpose: "authenticate registry"})
	testutil.FailErr(t, "generate bootstrapped secret", err)
	protected := runtime.Harvest.ValuesFor("root-1")
	if len(protected) != 1 || protected[0].Secret() == "" {
		t.Fatalf("generated secret was not screened: %d values", len(protected))
	}
	listed, err := authority.service.List(t.Context(), testdbseed.DefaultProjectID, "root-1")
	testutil.FailErr(t, "read durable secret metadata", err)
	if len(listed) != 1 || listed[0].Reference != metadata.Reference {
		t.Fatalf("generated reference missing: %+v", listed)
	}
	service := authority.service
	testutil.FailErr(t, "repeat capability bootstrap", runtime.BuildCapabilities(registry, authority))
	if authority.calls != 1 || runtime.Capabilities() != service {
		t.Fatal("repeat bootstrap replaced the live secret resolver")
	}
}

func TestCaptureScreensHarvestDuringBootstrapAndDurableValuesAtResolverHandoff(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	database := testdbfixture.Open(t, "screening.db")
	testdbseed.InsertSession(t, database, "root", testdbseed.DefaultProjectID)
	previous, err := secretcap.New(database, nil)
	testutil.FailErr(t, "open previous store", err)
	const retained = "orchard-retained-credential"
	_, err = previous.Put(t.Context(), secretcap.PutRequest{
		ProjectID: testdbseed.DefaultProjectID, OperationID: "mark", Name: "retained value",
		Purpose: "capture screening", Scope: secretcap.ScopeProject, Origin: secretcap.OriginFileMarked,
		PersonID: testdbseed.OwnerID(t, database), Value: retained,
	})
	testutil.FailErr(t, "seed retained evidence", err)

	runtime := New(t.Context(), database, nil, nil, nil)
	matcher, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "build matcher", err)
	const live = "orchard-live-credential"
	const diagnostic = "diagnostic " + live + " " + retained
	if control, _ := matcher.RedactLabeledSpansWhere(t.Context(), "", diagnostic, nil); control != diagnostic {
		t.Fatal("catalog alone matched the evidence fixture")
	}
	_, err = runtime.LoadMatcher(t.Context(), matcher)
	testutil.FailErr(t, "install capture screening", err)
	t.Cleanup(runtime.ReleaseRedactors)
	runtime.Harvest.Remember("root", secretmatch.Remembered{Secret: live, NonDisclosable: true})
	screen := func() string { return observability.RedactCaptureText(diagnostic) }
	before := screen()
	if strings.Contains(before, live) || !strings.Contains(before, "diagnostic") {
		t.Fatal("initial capture did not isolate harvested evidence")
	}

	var handoff string
	authority := &capabilityAuthority{observe: func() { handoff = screen() }}
	concurrent := make(chan string, 1)
	go func() { concurrent <- screen() }()
	err = runtime.BuildCapabilities(tools.NewDefaultRegistry(), authority)
	during := <-concurrent
	testutil.FailErr(t, "restore capabilities", err)
	if strings.Contains(during, live) || !strings.Contains(during, "diagnostic") {
		t.Fatal("concurrent capture lost harvested evidence")
	}
	for _, result := range []string{handoff, screen()} {
		if !strings.Contains(result, "diagnostic") || strings.Contains(result, live) || strings.Contains(result, retained) {
			t.Fatal("capture did not protect both sources after resolver publication")
		}
	}
}
