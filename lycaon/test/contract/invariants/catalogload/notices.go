package catalogload

import (
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/egressclass"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/preflight"
	"github.com/lycaon/lycaon/internal/session/stopping"
	"github.com/lycaon/lycaon/internal/session/turnsettlement"
	"github.com/lycaon/lycaon/internal/usernotice"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const noticesDir = "lycaon/config/packs/painted-wolf/platform/host/user-notices"

// preflightProbeCodes are the codes the readiness probes raise.
var preflightProbeCodes = []string{
	preflight.CodeOSBelowFloor, preflight.CodeConfigDirUnwritable, preflight.CodeHostFileLimitReached,
	preflight.CodeDiskSpaceLow, preflight.CodeCommandPathLimited, policycode.GitEngineUnavailable.String(),
	preflight.CodeScannerEngineUnavailable, policycode.BrowserEngineUnavailable.String(), preflight.CodeDecisionEngineUnavailable,
	preflight.CodeOCREngineUnavailable, preflight.CodeNoProviderConfigured, preflight.CodeLiteUnavailable,
}

func notices(r *invariants.Run) *usernotice.Config {
	return invariants.Part(r.Corpus, "user notices", func() (*usernotice.Config, error) {
		return usernotice.LoadNoticeDir(r.Path(noticesDir))
	})
}

func noticeFile(code string) string {
	return noticesDir + "/" + code + ".yaml"
}

// surfaceClosure asserts every raised code has a visible notice on surface
// and every notice claiming surface is raised.
func surfaceClosure(r *invariants.Run, surface, sourceFile string, raised map[string]bool, claimed []string, alsoRaised func(string) bool) {
	cfg := notices(r)
	r.Expect(len(raised), "codes raised on "+surface)
	for code := range raised {
		entry, ok := cfg.UserNotices[code]
		switch {
		case !ok:
			r.ReportInput(invariants.InputSite{File: sourceFile, Key: code}, invariants.ID{Call: "surface_closure", Finding: "missing_notice", Key: code}, "%s raises %s, which has no user notice", surface, code)
		case !entry.IsUserVisible():
			r.ReportInput(invariants.InputSite{File: noticeFile(code), Key: code}, invariants.ID{Call: "surface_closure", Finding: "hidden_notice", Key: code}, "%s raises %s, whose notice is not user visible", surface, code)
		case !entry.HasSurface(surface):
			r.ReportInput(invariants.InputSite{File: noticeFile(code), Key: code}, invariants.ID{Call: "surface_closure", Finding: "missing_surface", Key: code}, "%s raises %s, whose notice omits surfaces: [%s]", surface, code, surface)
		}
	}
	for _, code := range claimed {
		if !raised[code] && !alsoRaised(code) {
			r.ReportInput(invariants.InputSite{File: noticeFile(code), Key: code}, invariants.ID{Call: "surface_closure", Finding: "unraised_surface", Key: code}, "notice %s claims surface %s, which never raises it", code, surface)
		}
	}
}

var noticeClosure = []invariants.Invariant{{
	// Every raised API error code is declared, and every declared code raised.
	Name:    "api-error-codes-close-over-the-ledger",
	Claim:   "Every raised API error code is declared, and every declared code raised.",
	Anchors: []invariants.Anchor{invariants.Func("pkg/api", "AllApiErrorCodeValues")},
	Check: func(r *invariants.Run) {
		emitted := errorCodeInventory(r).emitted()
		declared := map[string]bool{}
		for _, code := range wire.AllApiErrorCodeValues() {
			declared[string(code)] = true
		}
		for code := range emitted {
			if !declared[code] {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "production raises undeclared code %s; add it to docs/openapi/vocab/ApiErrorCode.yaml", code)
			}
		}
		for code := range declared {
			if !emitted[code] {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "the ledger declares %s, which nothing raises", code)
			}
		}
	},
}, {
	Name:    "user-notice-host-error-closure",
	Claim:   "User notice host error closure.",
	Anchors: []invariants.Anchor{invariants.Named("internal/api", "promptHostErrorCode")},
	Check: func(r *invariants.Run) {
		srcFile := "lycaon/" + r.Declaration("internal/api", "promptHostErrorCode").File.Rel
		surfaceClosure(r, "host_error", srcFile, errorCodeInventory(r).hostErrors, usernotice.HostErrorCodes(notices(r)), func(string) bool { return false })
	},
}, {
	Name:    "user-notice-worker-failure-closure",
	Claim:   "User notice worker failure closure.",
	Anchors: []invariants.Anchor{invariants.Func("internal/worker", "ExecuteFailureCode")},
	Check: func(r *invariants.Run) {
		srcFile := "lycaon/" + r.Declaration("internal/worker", "ExecuteFailureCode").File.Rel
		surfaceClosure(r, "worker_failure", srcFile, errorCodeInventory(r).workerFailures, noticeSurfaceCodes(notices(r), "worker_failure"), func(string) bool { return false })
	},
}, {
	// Every settlement stop notice has visible copy, and every closeout notice
	// is one a settlement raises.
	Name:    "user-notice-closeout-blocked-closure",
	Claim:   "Every settlement stop notice has visible copy, and every closeout notice is one a settlement raises.",
	Anchors: []invariants.Anchor{invariants.Func("internal/session/turnsettlement", "NoticeCodes")},
	Check: func(r *invariants.Run) {
		raised := map[string]bool{}
		for _, code := range turnsettlement.NoticeCodes() {
			raised[code] = true
		}
		srcFile := "lycaon/" + r.Declaration("internal/session/turnsettlement", "NoticeCodes").File.Rel
		surfaceClosure(r, "closeout_blocked", srcFile, raised, noticeSurfaceCodes(notices(r), "closeout_blocked"), func(string) bool { return false })
	},
}, {
	// The notice a stop leaves in the chat has visible copy, and it is the only
	// transcript notice.
	Name:    "user-notice-transcript-closure",
	Claim:   "The notice a stop leaves in the chat has visible copy, and it is the only transcript notice.",
	Anchors: []invariants.Anchor{invariants.Package("internal/session/stopping")},
	Check: func(r *invariants.Run) {
		raised := map[string]bool{stopping.PromptNotRestoredCode: true}
		srcFile := "lycaon/" + r.Declaration("internal/session/stopping", "PromptNotRestoredCode").File.Rel
		surfaceClosure(r, "transcript", srcFile, raised, noticeSurfaceCodes(notices(r), "transcript"), func(string) bool { return false })
	},
}, {
	// HTTP notices are raised by handlers or handed to them as typed values;
	// a few are raised outside writeError by design.
	Name:    "user-notice-http-closure",
	Claim:   "HTTP notices are raised by handlers or handed to them as typed values; a few are raised outside writeError by design.",
	Anchors: []invariants.Anchor{invariants.Dir(noticesDir)},
	Exempt: []invariants.Exemption{
		{Call: "surface_closure", Finding: "unraised_surface", Key: "outbound_secret_denied", Reason: "tool-reject facing notice; the path is tool_approval and a structured reject"},
		{Call: "surface_closure", Finding: "unraised_surface", Key: "GIT_INTERNALS_WRITE_DENIED", Reason: "tool-reject facing notice for the native git-internals write sink"},
		{Call: "surface_closure", Finding: "unraised_surface", Key: "GIT_SIGNING_UNSUPPORTED", Reason: "tool and gitexec facing notice when repository policy requires signing"},
		{Call: "surface_closure", Finding: "unraised_surface", Key: "GIT_REPO_CONFIG_UNSAFE", Reason: "tool and gitexec facing notice when a repository config names programs git would run"},
	},
	Check: func(r *invariants.Run) {
		inv := errorCodeInventory(r)
		surfaceClosure(r, "http", "docs/openapi/vocab/ApiErrorCode.yaml", inv.handlers, noticeSurfaceCodes(notices(r), "http"), func(code string) bool {
			return inv.typed[code] || r.Exempt(invariants.ID{Call: "surface_closure", Finding: "unraised_surface", Key: code})
		})
	},
}, {
	// The ledger and the notice catalog list the same codes, beyond the
	// notices raised outside the API.
	Name:    "user-notice-ledger-is-documented",
	Claim:   "The ledger and the notice catalog list the same codes, beyond the notices raised outside the API.",
	Anchors: []invariants.Anchor{invariants.Func("pkg/api", "AllApiErrorCodeValues")},
	Exempt: append([]invariants.Exemption{
		{Call: "ledger_notices", Finding: "undeclared_notice", Key: "session_aborted", Reason: "documented user_visible:false; a host abort is not surfaced on the notice rail"},
		{Call: "ledger_notices", Finding: "undeclared_notice", Key: "GIT_INTERNALS_WRITE_DENIED", Reason: "tool-reject facing notice for the native git-internals write sink"},
		{Call: "ledger_notices", Finding: "undeclared_notice", Key: "GIT_SIGNING_UNSUPPORTED", Reason: "gitexec and tool facing notice when repository policy requires signing"},
		{Call: "ledger_notices", Finding: "undeclared_notice", Key: "GIT_REPO_CONFIG_UNSAFE", Reason: "gitexec and tool facing notice when a repository config names programs git would run"},
		{Call: "ledger_notices", Finding: "undeclared_notice", Key: "outbound_secret_denied", Reason: "approval-card facing notice for the outbound secret screen"},
	}, preflightNoticeExemptions()...),
	Check: func(r *invariants.Run) {
		cfg := notices(r)
		declared := map[string]bool{}
		for _, code := range wire.AllApiErrorCodeValues() {
			declared[string(code)] = true
			if _, ok := cfg.UserNotices[string(code)]; !ok {
				r.ReportInput(invariants.InputSite{File: "docs/openapi/vocab/ApiErrorCode.yaml", Key: string(code)}, invariants.ID{Call: "ledger_notices", Finding: "missing_notice", Key: string(code)}, "the ledger declares %s, which has no user notice", code)
			}
		}
		for _, code := range append(turnsettlement.NoticeCodes(), stopping.PromptNotRestoredCode) {
			declared[code] = true
		}
		for code := range cfg.UserNotices {
			id := invariants.ID{Call: "ledger_notices", Finding: "undeclared_notice", Key: code}
			if !declared[code] && !r.Exempt(id) {
				r.ReportInput(invariants.InputSite{File: noticeFile(code), Key: code}, id, "user notice %s is not in the ApiErrorCode vocabulary", code)
			}
		}
	},
}, {
	// A probe's code has a visible preflight notice with a title and a
	// suggested action: preflight reports and never remediates.
	Name:    "preflight-probe-codes-have-actionable-notices",
	Claim:   "A probe's code has a visible preflight notice with a title and a suggested action: preflight reports and never remediates.",
	Anchors: []invariants.Anchor{invariants.Package("internal/preflight")},
	Check: func(r *invariants.Run) {
		cfg := notices(r)
		for _, code := range preflightProbeCodes {
			entry, ok := cfg.UserNotices[code]
			if !ok || !entry.IsUserVisible() || !entry.HasSurface("preflight") {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "preflight code %s needs a user-visible notice on surfaces: [preflight]", code)
				continue
			}
			copy := usernotice.RenderCopy(entry, nil)
			if strings.TrimSpace(copy.SuggestedAction) == "" || strings.TrimSpace(copy.Title) == "" {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "preflight code %s needs a title and a suggested action", code)
			}
		}
	},
}, {
	// Every notice on the preflight surface is raised by a probe and scoped
	// to the app, the only scope readiness renders.
	Name:    "preflight-notices-are-raised-and-app-scoped",
	Claim:   "Every notice on the preflight surface is raised by a probe and scoped to the app, the only scope readiness renders.",
	Anchors: []invariants.Anchor{invariants.Dir(noticesDir)},
	Check: func(r *invariants.Run) {
		cfg := notices(r)
		for _, code := range noticeSurfaceCodes(cfg, "preflight") {
			if !contains(preflightProbeCodes, code) {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "notice %s claims surfaces: [preflight], which no probe raises", code)
			}
			if entry := cfg.UserNotices[code]; entry.Notification != nil {
				for _, res := range entry.Notification.Normalized() {
					if res.Scope != usernotice.ScopeApp {
						r.Report(invariants.ID{Call: "check", Finding: "violation"}, "preflight notice %s resolution %s is scoped %s; readiness renders app scope only", code, res.ID, res.Scope)
					}
				}
			}
		}
	},
}, {
	// An egress failure the user should see has a visible notice.
	Name:    "egress-failure-codes-have-notices",
	Claim:   "An egress failure the user should see has a visible notice.",
	Anchors: []invariants.Anchor{invariants.Func("internal/egressclass", "All")},
	Check: func(r *invariants.Run) {
		cfg := notices(r)
		for _, c := range egressclass.All() {
			if c.NoticeCode == "" {
				continue
			}
			if entry, ok := cfg.UserNotices[c.NoticeCode]; !ok || !entry.IsUserVisible() {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "egress class %s notice %s needs a user-visible row in host/user-notices", c.ID, c.NoticeCode)
			}
		}
	},
}, {
	// The agent catalog loads with its profiles.
	Name:    "agent-config-loads",
	Claim:   "The agent catalog loads with its profiles.",
	Anchors: []invariants.Anchor{invariants.Func("internal/agentdef", "LoadEffective")},
	Check: func(r *invariants.Run) {
		profiles, err := agentdef.LoadEffective()
		r.Must(err)
		r.Expect(len(profiles), "agent profiles")
	},
}, {
	// The demo workflows ship in the bundled catalog.
	Name:    "bundled-catalog-ships-the-demo-workflows",
	Claim:   "The demo workflows ship in the bundled catalog.",
	Anchors: []invariants.Anchor{invariants.Func("internal/workflow/definition", "RegistryFromDirs")},
	Check: func(r *invariants.Run) {
		all := manifests(r)
		for _, key := range []string{"plan@1.0.1", "plan@1.0.0", "security-survey@2.0.1", "recon-pack@1.0.1", "recon-pack@1.0.0", "bugbash@1.1.1", "bugbash@1.1.0", "options@1.0.1", "options@1.0.0", "implement@1.0.0"} {
			if _, ok := all[key]; !ok {
				r.Report(invariants.ID{Call: "check", Finding: "violation"}, "the bundled catalog has no %s", key)
			}
		}
	},
}}

func preflightNoticeExemptions() []invariants.Exemption {
	out := make([]invariants.Exemption, 0, len(preflightProbeCodes))
	for _, code := range preflightProbeCodes {
		out = append(out, invariants.Exemption{Call: "ledger_notices", Finding: "undeclared_notice", Key: code, Reason: "a preflight probe raises it outside writeError"})
	}
	return out
}

// noticeSurfaceCodes lists, sorted, the user-visible notice codes registered for surface.
func noticeSurfaceCodes(cfg *usernotice.Config, surface string) []string {
	var codes []string
	for code, entry := range cfg.UserNotices {
		if entry.IsUserVisible() && entry.HasSurface(surface) {
			codes = append(codes, code)
		}
	}
	sort.Strings(codes)
	return codes
}
