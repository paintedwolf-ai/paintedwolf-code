package authzcontext_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/authzcontext/authztest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBuildExternalAccess_roundTripAndSeal(t *testing.T) {
	ea := authzcontext.BuildExternalAccess(authzcontext.ExternalAccessInput{
		Endpoints: []authzcontext.ExternalAccessEndpointInput{
			{Host: "db.example.com", Port: 5432, Transport: "socks_tcp", Allowed: true},
			{Host: "db.example.com", Port: 5432, Transport: "socks_tcp", Allowed: true},
			{Host: "api.example.com", Port: 443, Transport: "http_connect", Allowed: false},
		},
		Sockets: []authzcontext.ExternalAccessSocketInput{
			{ApprovedPath: "/tmp/b.sock", ResolvedPath: "/tmp/b.sock", Scope: "chat"},
			{ApprovedPath: "/tmp/a.sock", ResolvedPath: "/tmp/a.sock", Scope: "current_action"},
		},
		DeclaredDestinations: []string{"db.example.com:5432?token=secret", "https://x.example/path?api_key=abc"},
		Direct:               true,
		Detections: []api.ExternalAccessDetection{{
			PackID: "pack", RuleID: "rule", Level: "high", ActionID: "call-1",
		}},
	})
	if ea == nil {
		t.Fatal("expected ExternalAccess")
	}
	if ea.VisibilitySummary != api.ExternalAccessVisibilitySummaryMixed {
		t.Fatalf("summary = %q want mixed", ea.VisibilitySummary)
	}
	if len(ea.Endpoints) != 2 {
		t.Fatalf("endpoints = %d want 2 after dedupe", len(ea.Endpoints))
	}
	var socksEP *api.ExternalAccessEndpoint
	for i := range ea.Endpoints {
		if ea.Endpoints[i].Transport == api.ExternalAccessTransportSocksTCP {
			socksEP = &ea.Endpoints[i]
		}
	}
	if socksEP == nil || socksEP.AttemptCount != 2 {
		t.Fatalf("socks endpoint attempts = %+v", socksEP)
	}
	if socksEP.Visibility != api.ExternalAccessVisibilityObserved {
		t.Fatalf("endpoint visibility = %q", socksEP.Visibility)
	}
	if len(ea.Sockets) != 2 {
		t.Fatalf("sockets = %d", len(ea.Sockets))
	}
	if ea.Sockets[0].ResolvedPath != "/tmp/a.sock" {
		t.Fatalf("socket order = %#v", ea.Sockets)
	}
	if ea.Sockets[0].ConnectionVisibility != api.ExternalAccessVisibilityUnobserved {
		t.Fatal("socket connection must stay unobserved")
	}
	if ea.Direct == nil || ea.Direct.ActualDestinationVisibility != api.ExternalAccessVisibilityUnobserved {
		t.Fatalf("direct = %+v", ea.Direct)
	}
	for _, d := range ea.DeclaredDestinations {
		if strings.Contains(d, "secret") || strings.Contains(d, "abc") {
			t.Fatalf("declared destination leaked secret: %q", d)
		}
	}
	for _, ep := range ea.Endpoints {
		for _, d := range ea.DeclaredDestinations {
			if ep.Host != "" && strings.Contains(d, ep.Host) && ep.Visibility == api.ExternalAccessVisibilityObserved {
				// declared strings may mention the same host; they must not be endpoint rows
				continue
			}
		}
	}

	raw, err := json.Marshal(authzcontext.EventDetail{ExternalAccess: ea})
	testutil.FailErr(t, "marshal detail", err)
	var round authzcontext.EventDetail
	if err := json.Unmarshal(raw, &round); err != nil {
		testutil.FailErr(t, "unmarshal detail", err)
	}
	if round.ExternalAccess == nil || round.ExternalAccess.VisibilitySummary != api.ExternalAccessVisibilitySummaryMixed {
		t.Fatalf("round-trip = %+v", round.ExternalAccess)
	}

	ledgerStore := authztest.NewStore(t, "sess-ea")
	ledger := &authzcontext.Ledger{Store: ledgerStore}
	ledger.AppendRecord(context.Background(), authzcontext.RecordInput{
		SessionID:  "sess-ea",
		Action:     authzcontext.EventActionCapabilityApplied,
		Outcome:    authzcontext.EventOutcomeAllowed,
		ResolvedBy: authzcontext.ResolvedByHuman,
		ToolName:   "command",
		Detail: authzcontext.DetailInput{
			Tool:                "command",
			AuthorizationSource: "never_ask",
			ExternalAccess:      ea,
		},
	})
	rows, err := ledgerStore.ListEvents(context.Background(), "sess-ea")
	testutil.FailErr(t, "list", err)
	if len(rows) != 1 {
		t.Fatalf("persisted events = %d, want 1", len(rows))
	}
	var persisted authzcontext.EventDetail
	testutil.FailErr(t, "unmarshal persisted detail", json.Unmarshal([]byte(rows[0].DetailJSON), &persisted))
	if persisted.ExternalAccess == nil {
		t.Fatalf("persisted event dropped external_access: %s", rows[0].DetailJSON)
	}
	if !reflect.DeepEqual(persisted.ExternalAccess, ea) {
		t.Fatalf("persisted external_access = %+v, want %+v", persisted.ExternalAccess, ea)
	}
	if br := authzcontext.VerifyEvents("sess-ea", rows); br != nil {
		t.Fatalf("verify: %+v", br)
	}
}

func TestBuildExternalAccess_capsAndOrdering(t *testing.T) {
	sockets := make([]authzcontext.ExternalAccessSocketInput, 0, 12)
	for i := 0; i < 12; i++ {
		path := "/tmp/sock-" + string(rune('a'+i%26)) + string(rune('0'+i/26)) + ".sock"
		if i < 10 {
			path = "/tmp/" + string(rune('a'+i)) + ".sock"
		}
		sockets = append(sockets, authzcontext.ExternalAccessSocketInput{
			ApprovedPath: path, ResolvedPath: path, Scope: "chat",
		})
	}
	ea := authzcontext.BuildExternalAccess(authzcontext.ExternalAccessInput{Sockets: sockets})
	if len(ea.Sockets) != authzcontext.MaxExternalAccessSockets {
		t.Fatalf("sockets capped = %d want %d", len(ea.Sockets), authzcontext.MaxExternalAccessSockets)
	}
	for i := 1; i < len(ea.Sockets); i++ {
		if ea.Sockets[i-1].ResolvedPath > ea.Sockets[i].ResolvedPath {
			t.Fatalf("sockets not sorted: %#v", ea.Sockets)
		}
	}
}

// Socket paths under the home folder are recorded home-relative, and a query
// suffix never reaches the record.
func TestBuildExternalAccess_redactsSocketPaths(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	ea := authzcontext.BuildExternalAccess(authzcontext.ExternalAccessInput{
		Sockets: []authzcontext.ExternalAccessSocketInput{{
			ApprovedPath: filepath.Join(home, ".colima", "docker.sock") + "?token=secret",
			ResolvedPath: filepath.Join(home, ".colima", "default", "docker.sock"),
			Scope:        "chat",
		}},
	})
	want := []api.ExternalAccessSocket{{
		ApprovedPath:          "~/.colima/docker.sock",
		ResolvedPath:          "~/.colima/default/docker.sock",
		Scope:                 "chat",
		CapabilityVisibility:  api.ExternalAccessVisibilityObserved,
		ConnectionVisibility:  api.ExternalAccessVisibilityUnobserved,
		InnerEffectVisibility: api.ExternalAccessVisibilityUnobserved,
		Authority:             api.ExternalAccessSocketAuthorityOutsideSandboxDaemon,
	}}
	if !reflect.DeepEqual(ea.Sockets, want) {
		t.Fatalf("sockets = %+v\nwant %+v", ea.Sockets, want)
	}
}

// A socket grant records the outer socket only: no mediated endpoint is
// invented for what the daemon behind it does.
func TestBuildExternalAccess_socketInventsNoInnerEffects(t *testing.T) {
	ea := authzcontext.BuildExternalAccess(authzcontext.ExternalAccessInput{
		Sockets: []authzcontext.ExternalAccessSocketInput{{
			ApprovedPath: "/var/run/docker.sock", ResolvedPath: "/var/run/docker.sock", Scope: "chat",
		}},
	})
	if len(ea.Endpoints) != 0 || len(ea.DeclaredDestinations) != 0 || ea.Direct != nil {
		t.Fatalf("socket authority invented other access: %+v", ea)
	}
	if len(ea.Sockets) != 1 || ea.Sockets[0].InnerEffectVisibility != api.ExternalAccessVisibilityUnobserved {
		t.Fatalf("sockets = %+v, want the outer socket with unobserved inner effects", ea.Sockets)
	}
	if !slices.Equal(ea.Modes, []api.ExternalAccessMode{api.ExternalAccessModeLocalSocket}) {
		t.Fatalf("modes = %v", ea.Modes)
	}
	if ea.VisibilitySummary != api.ExternalAccessVisibilitySummaryUnobserved {
		t.Fatalf("summary = %q", ea.VisibilitySummary)
	}
}

func TestBuildExternalAccess_declaredNeverObservedEndpoints(t *testing.T) {
	ea := authzcontext.BuildExternalAccess(authzcontext.ExternalAccessInput{
		DeclaredDestinations: []string{"db.example.com:5432"},
	})
	if len(ea.Endpoints) != 0 {
		t.Fatalf("declared must not become endpoints: %#v", ea.Endpoints)
	}
	if ea.VisibilitySummary != api.ExternalAccessVisibilitySummaryDeclared {
		t.Fatalf("summary = %q", ea.VisibilitySummary)
	}

	// Direct execution keeps declarations declared and marks the real
	// destinations unobserved.
	direct := authzcontext.BuildExternalAccess(authzcontext.ExternalAccessInput{
		Direct:               true,
		DeclaredDestinations: []string{"198.51.100.9:443", "example.test:22"},
	})
	if len(direct.Endpoints) != 0 {
		t.Fatalf("declared must not become endpoints: %#v", direct.Endpoints)
	}
	if !slices.Equal(direct.DeclaredDestinations, []string{"198.51.100.9:443", "example.test:22"}) {
		t.Fatalf("declared = %v", direct.DeclaredDestinations)
	}
	if direct.Direct == nil || direct.Direct.ActualDestinationVisibility != api.ExternalAccessVisibilityUnobserved {
		t.Fatalf("direct = %+v", direct.Direct)
	}
	if !slices.Equal(direct.Modes, []api.ExternalAccessMode{api.ExternalAccessModeDirectIP}) {
		t.Fatalf("modes = %v", direct.Modes)
	}
	if direct.VisibilitySummary != api.ExternalAccessVisibilitySummaryUnobserved {
		t.Fatalf("summary = %q", direct.VisibilitySummary)
	}
}

func TestBuildExternalAccess_emptyUnknownAndAffirmativeNone(t *testing.T) {
	empty := authzcontext.BuildExternalAccess(authzcontext.ExternalAccessInput{})
	if empty.VisibilitySummary != api.ExternalAccessVisibilitySummaryUnknown {
		t.Fatalf("empty = %q want unknown", empty.VisibilitySummary)
	}
	none := authzcontext.BuildExternalAccess(authzcontext.ExternalAccessInput{AffirmativeNone: true})
	if none.VisibilitySummary != api.ExternalAccessVisibilitySummaryNone {
		t.Fatalf("none = %q", none.VisibilitySummary)
	}
	malformed := authzcontext.BuildExternalAccess(authzcontext.ExternalAccessInput{Malformed: true})
	if malformed.VisibilitySummary != api.ExternalAccessVisibilitySummaryUnknown {
		t.Fatalf("malformed = %q", malformed.VisibilitySummary)
	}
	// Unobserved access is known access, distinct from missing detail.
	direct := authzcontext.BuildExternalAccess(authzcontext.ExternalAccessInput{Direct: true})
	if direct.VisibilitySummary != api.ExternalAccessVisibilitySummaryUnobserved {
		t.Fatalf("direct = %q want unobserved", direct.VisibilitySummary)
	}
}

func TestEventDetailWithoutExternalAccessStillVerifies(t *testing.T) {
	ledgerStore := authztest.NewStore(t, "sess-no-access")
	ledger := &authzcontext.Ledger{Store: ledgerStore}
	ledger.AppendRecord(context.Background(), authzcontext.RecordInput{
		SessionID:  "sess-no-access",
		Action:     authzcontext.EventActionToolDenied,
		Outcome:    authzcontext.EventOutcomeDenied,
		ResolvedBy: authzcontext.ResolvedBySystemDeny,
		ToolName:   "command",
		Detail:     authzcontext.DetailInput{Tool: "command", RejectCode: "approval_denied"},
	})
	rows, err := ledgerStore.ListEvents(context.Background(), "sess-no-access")
	testutil.FailErr(t, "list", err)
	var detail authzcontext.EventDetail
	if err := json.Unmarshal([]byte(rows[0].DetailJSON), &detail); err != nil {
		testutil.FailErr(t, "unmarshal", err)
	}
	if detail.ExternalAccess != nil {
		t.Fatalf("detail must omit external_access, got %+v", detail.ExternalAccess)
	}
	if br := authzcontext.VerifyEvents("sess-no-access", rows); br != nil {
		t.Fatalf("verify: %+v", br)
	}
}

// A declared destination keeps its scheme, host and path and nothing a
// query, fragment or user part carried, whatever those parts are named.
func TestDeclaredDestinationsDropQueryFragmentAndUser(t *testing.T) {
	for _, base := range []string{"https://x.example/path", "db.example.com:5432", "ssh://host.example"} {
		for _, user := range []string{"", "me:pw@"} {
			for _, suffix := range []string{"", "?q=v", "?api_key=v", "?region=v&x=y", "#frag", "?q=v#frag", "?"} {
				raw := base + suffix
				if user != "" && strings.Contains(base, "://") {
					raw = strings.Replace(raw, "://", "://"+user, 1)
				}
				ea := authzcontext.BuildExternalAccess(authzcontext.ExternalAccessInput{DeclaredDestinations: []string{raw}, Direct: true})
				if ea == nil || len(ea.DeclaredDestinations) != 1 {
					t.Fatalf("%q: %+v", raw, ea)
				}
				if got := ea.DeclaredDestinations[0]; got != base {
					t.Errorf("%q: declared %q, want %q", raw, got, base)
				}
			}
		}
	}
}
