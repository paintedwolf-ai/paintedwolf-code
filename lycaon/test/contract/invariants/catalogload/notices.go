package catalogload

import (
	"go/token"
	"slices"
	"sort"
	"strings"

	"github.com/paintedwolf-ai/snib"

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
	preflight.CodeExtensionRecoveryConflict,
}

// PreflightProbeCodes returns the codes the readiness probes raise.
func PreflightProbeCodes() []string {
	return slices.Clone(preflightProbeCodes)
}

func notices(r *invariants.Run) *usernotice.Config {
	return invariants.FamilyPart(r.Corpus, "user notices", func() (*usernotice.Config, error) {
		return usernotice.LoadNoticeDir(r.Path(noticesDir))
	})
}

// NoticeSite returns the declared unit, or the absent file when a producer
// has no matching notice. Both YAML extensions are supported by the loader.
func NoticeSite(r *invariants.Run, code string) snib.InputSite {
	files := invariants.FamilyPart(r.Corpus, "notice paths", func() (map[string]string, error) {
		paths := map[string]string{}
		for _, f := range r.Tree(noticesDir, ".yaml", ".yml") {
			if !strings.Contains(f.Rel, "/") {
				key := strings.TrimSuffix(strings.TrimSuffix(f.Rel, ".yaml"), ".yml")
				paths[key] = noticesDir + "/" + f.Rel
			}
		}
		return paths, nil
	})
	if file := files[code]; file != "" {
		return snib.InputSite{File: file, Key: code, Line: invariants.YAML(r, file).Node.Line}
	}
	return snib.InputSite{File: noticesDir + "/" + code + ".yaml", Key: code}
}

// surfaceClosure asserts every raised code has a visible notice on surface
// and every notice claiming surface is raised.
func surfaceClosure(r *invariants.Run, surface string, raised map[string]token.Pos, claimed []string, alsoRaised func(string) bool) {
	cfg := notices(r)
	r.Expect(len(raised), "codes raised on "+surface)
	for code := range raised {
		entry, ok := cfg.UserNotices[code]
		site := NoticeSite(r, code)
		site.Key = "raised:" + code
		switch {
		case !ok:
			r.ReportAt(raised[code], invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s raises %s, which has no user notice", surface, code)
		case !entry.IsUserVisible():
			r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s raises %s, whose notice is not user visible", surface, code)
		case !entry.HasSurface(surface):
			r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s raises %s, whose notice omits surfaces: [%s]", surface, code, surface)
		}
	}
	for _, code := range claimed {
		if !raised[code].IsValid() && !alsoRaised(code) {
			r.ReportInput(NoticeSite(r, code), invariants.ID{Call: "check", Finding: "violation", Key: NoticeSite(r, code).Key}, "notice %s claims surface %s, which never raises it", code, surface)
		}
	}
}

var noticeClosure = []invariants.Invariant{{
	Name:    "api-error-codes-close-over-the-ledger",
	Claim:   "Production API error codes and ledger entries must refer to each other.",
	Anchors: []invariants.Anchor{invariants.Func("pkg/api", "AllApiErrorCodeValues")},
	Check: func(r *invariants.Run) {
		emitted := errorCodeInventory(r).emitted()
		declared := map[string]bool{}
		for _, code := range wire.AllApiErrorCodeValues() {
			declared[string(code)] = true
		}
		for code := range emitted {
			if !declared[code] {
				r.ReportAt(emitted[code], invariants.ID{Call: "check", Finding: "violation", Key: code}, "production raises undeclared code %s; add it to docs/openapi/vocab/ApiErrorCode.yaml", code)
			}
		}
		for code := range declared {
			if !emitted[code].IsValid() {
				r.ReportAt(r.FuncDecl("pkg/api", "AllApiErrorCodeValues").Pos(), invariants.ID{Call: "check", Finding: "violation", Key: code}, "the ledger declares %s, which nothing raises", code)
			}
		}
	},
}, {
	Name:    "user-notice-host-error-closure",
	Claim:   "Host error emissions and visible notices must agree.",
	Anchors: []invariants.Anchor{invariants.Named("internal/api", "promptHostErrorCode")},
	Check: func(r *invariants.Run) {
		surfaceClosure(r, "host_error", errorCodeInventory(r).hostErrors, usernotice.HostErrorCodes(notices(r)), func(string) bool { return false })
	},
}, {
	Name:    "user-notice-worker-failure-closure",
	Claim:   "Worker failure emissions and visible notices must agree.",
	Anchors: []invariants.Anchor{invariants.Func("internal/worker", "ExecuteFailureCode")},
	Check: func(r *invariants.Run) {
		surfaceClosure(r, "worker_failure", errorCodeInventory(r).workerFailures, noticeSurfaceCodes(notices(r), "worker_failure"), func(string) bool { return false })
	},
}, {
	Name:    "user-notice-closeout-blocked-closure",
	Claim:   "Settlement stop codes and visible closeout notices must agree.",
	Anchors: []invariants.Anchor{invariants.Func("internal/session/turnsettlement", "NoticeCodes")},
	Check: func(r *invariants.Run) {
		raised := map[string]token.Pos{}
		pos := r.FuncDecl("internal/session/turnsettlement", "NoticeCodes").Pos()
		for _, code := range turnsettlement.NoticeCodes() {
			raised[code] = pos
		}
		surfaceClosure(r, "closeout_blocked", raised, noticeSurfaceCodes(notices(r), "closeout_blocked"), func(string) bool { return false })
	},
}, {
	// The notice a stop leaves in the chat has visible copy, and it is the only
	// transcript notice.
	Name:    "user-notice-transcript-closure",
	Claim:   "Transcript stop notices and visible transcript notices must agree.",
	Anchors: []invariants.Anchor{invariants.Package("internal/session/stopping")},
	Check: func(r *invariants.Run) {
		pos := r.Declaration("internal/session/stopping", "PromptNotRestoredCode").Pos
		raised := map[string]token.Pos{stopping.PromptNotRestoredCode: pos}
		surfaceClosure(r, "transcript", raised, noticeSurfaceCodes(notices(r), "transcript"), func(string) bool { return false })
	},
}, {
	// HTTP notices are raised by handlers or handed to them as typed values;
	// a few are raised outside writeError by design.
	Name:    "user-notice-http-closure",
	Claim:   "HTTP error emissions and visible notices must agree.",
	Anchors: []invariants.Anchor{invariants.Dir(noticesDir)},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "outbound_secret_denied", Reason: "tool-reject facing notice; the path is tool_approval and a structured reject"},
		{Call: "check", Finding: "violation", Key: "GIT_INTERNALS_WRITE_DENIED", Reason: "tool-reject facing notice for the native git-internals write sink"},
		{Call: "check", Finding: "violation", Key: "GIT_SIGNING_UNSUPPORTED", Reason: "tool and gitexec facing notice when repository policy requires signing"},
		{Call: "check", Finding: "violation", Key: "GIT_REPO_CONFIG_UNSAFE", Reason: "tool and gitexec facing notice when a repository config names programs git would run"},
	},
	Check: func(r *invariants.Run) {
		inv := errorCodeInventory(r)
		surfaceClosure(r, "http", inv.handlers, noticeSurfaceCodes(notices(r), "http"), func(code string) bool { return inv.typed[code].IsValid() })
	},
}, {
	Name:    "user-notice-ledger-is-documented",
	Claim:   "The error code vocabulary and notice catalog must agree outside declared exceptions.",
	Anchors: []invariants.Anchor{invariants.Func("pkg/api", "AllApiErrorCodeValues")},
	Exempt: append([]invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "session_aborted", Reason: "documented user_visible:false; a host abort is not surfaced on the notice rail"},
		{Call: "check", Finding: "violation", Key: "GIT_INTERNALS_WRITE_DENIED", Reason: "tool-reject facing notice for the native git-internals write sink"},
		{Call: "check", Finding: "violation", Key: "GIT_SIGNING_UNSUPPORTED", Reason: "gitexec and tool facing notice when repository policy requires signing"},
		{Call: "check", Finding: "violation", Key: "GIT_REPO_CONFIG_UNSAFE", Reason: "gitexec and tool facing notice when a repository config names programs git would run"},
		{Call: "check", Finding: "violation", Key: "outbound_secret_denied", Reason: "approval-card facing notice for the outbound secret screen"},
	}, preflightNoticeExemptions()...),
	Check: func(r *invariants.Run) {
		cfg := notices(r)
		declared := map[string]bool{}
		for _, code := range wire.AllApiErrorCodeValues() {
			declared[string(code)] = true
			if _, ok := cfg.UserNotices[string(code)]; !ok {
				r.ReportAt(r.FuncDecl("pkg/api", "AllApiErrorCodeValues").Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "missing:" + string(code)}, "the ledger declares %s, which has no user notice", code)
			}
		}
		for _, code := range append(turnsettlement.NoticeCodes(), stopping.PromptNotRestoredCode) {
			declared[code] = true
		}
		for code := range cfg.UserNotices {
			if !declared[code] {
				r.ReportInput(NoticeSite(r, code), invariants.ID{Call: "check", Finding: "violation", Key: NoticeSite(r, code).Key}, "user notice %s is not in the ApiErrorCode vocabulary", code)
			}
		}
	},
}, {
	Name:    "preflight-probe-codes-have-actionable-notices",
	Claim:   "Every preflight code must have a visible preflight notice.",
	Anchors: []invariants.Anchor{invariants.Package("internal/preflight")},
	Check: func(r *invariants.Run) {
		cfg := notices(r)
		for _, code := range preflightProbeCodes {
			entry, ok := cfg.UserNotices[code]
			if !ok || !entry.IsUserVisible() || !entry.HasSurface("preflight") {
				r.ReportInput(NoticeSite(r, code), invariants.ID{Call: "check", Finding: "violation", Key: NoticeSite(r, code).Key}, "preflight code %s needs a user-visible notice on surfaces: [preflight]", code)
			}
		}
	},
}, {
	Name:    "preflight-notices-are-raised-and-app-scoped",
	Claim:   "Preflight notices must be raised by an app-scoped probe.",
	Anchors: []invariants.Anchor{invariants.Dir(noticesDir)},
	Check: func(r *invariants.Run) {
		cfg := notices(r)
		for _, code := range noticeSurfaceCodes(cfg, "preflight") {
			if !contains(preflightProbeCodes, code) {
				r.ReportInput(NoticeSite(r, code), invariants.ID{Call: "check", Finding: "violation", Key: NoticeSite(r, code).Key}, "notice %s claims surfaces: [preflight], which no probe raises", code)
			}
			if entry := cfg.UserNotices[code]; entry.Notification != nil {
				for _, res := range entry.Notification.Normalized() {
					if res.Scope != usernotice.ScopeApp {
						r.ReportInput(NoticeSite(r, code), invariants.ID{Call: "check", Finding: "violation", Key: NoticeSite(r, code).Key}, "preflight notice %s resolution %s is scoped %s; readiness renders app scope only", code, res.ID, res.Scope)
					}
				}
			}
		}
	},
}, {
	Name:    "egress-failure-codes-have-notices",
	Claim:   "Each egress failure code must have an appropriate notice.",
	Anchors: []invariants.Anchor{invariants.Func("internal/egressclass", "All")},
	Check: func(r *invariants.Run) {
		cfg := notices(r)
		for _, c := range egressclass.All() {
			if c.NoticeCode == "" {
				continue
			}
			if entry, ok := cfg.UserNotices[c.NoticeCode]; !ok || !entry.IsUserVisible() {
				r.ReportInput(NoticeSite(r, c.NoticeCode), invariants.ID{Call: "check", Finding: "violation", Key: NoticeSite(r, c.NoticeCode).Key}, "egress class %s notice %s needs a user-visible row in host/user-notices", c.ID, c.NoticeCode)
			}
		}
	},
}}

func preflightNoticeExemptions() []invariants.Exemption {
	out := make([]invariants.Exemption, 0, len(preflightProbeCodes))
	for _, code := range preflightProbeCodes {
		out = append(out, invariants.Exemption{Call: "check", Finding: "violation", Key: code, Reason: "a preflight probe raises it outside writeError"})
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
