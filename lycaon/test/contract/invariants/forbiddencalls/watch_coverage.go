package forbiddencalls

import (
	"fmt"
	"go/ast"
	"go/token"
	"path"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var watchCoverage = []invariants.Invariant{{
	// A truncated watch stops the epoch moving without reporting it, so epoch
	// equality is trusted only after consulting repochange.Coverage or
	// DirWatched at the grain of the claim.
	Name:    "epoch-fast-paths-consult-watch-coverage",
	Anchors: []invariants.Anchor{invariants.Func("internal/repochange", "EpochCurrent")},
	Exempt:  epochTrustExemptions,
	Check: func(r *invariants.Run) {
		var funcs []*epochFunc
		for _, f := range r.GoFiles(invariants.Production, "internal", "cmd", "pkg", "config") {
			if isDoorTestSupport(f) {
				continue
			}
			f.Funcs(func(fn *ast.FuncDecl) { funcs = append(funcs, inspectEpochFunc(f.Rel, fn)) })
		}
		for _, violation := range checkWatchCoverageFuncs(funcs, r.Exempt) {
			r.Report("%s", violation)
		}
	},
}}

func checkWatchCoverageFuncs(funcs []*epochFunc, exempt func(string) bool) []string {
	consultsCatalog, consultsCred := coverageConsultingFuncs(funcs)
	var violations []string
	for _, fn := range funcs {
		if fn.comparesCredEpochs && !exempt(fn.key+"#credential") && !consultsCred[fn] {
			violations = append(violations, fmt.Sprintf("%s trusts credential epoch equality without repochange.CredentialCoverage", fn.key))
		}
		if fn.comparesEpochs && !exempt(fn.key) && !consultsCatalog[fn] {
			violations = append(violations, fmt.Sprintf("%s trusts epoch equality without repochange.Coverage or DirWatched", fn.key))
		}
	}
	return violations
}

type epochFunc struct {
	key                string // repo-relative file:FuncName
	name               string // function name alone, for call resolution
	pkg                string // repo-relative package directory
	comparesEpochs     bool
	comparesCredEpochs bool
	consultsCatalog    bool
	consultsCred       bool
	calls              []string
}

func inspectEpochFunc(rel string, fn *ast.FuncDecl) *epochFunc {
	info := &epochFunc{key: fmt.Sprintf("%s:%s", rel, fn.Name.Name), name: fn.Name.Name,
		pkg: path.Dir(rel)}
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if (node.Op == token.EQL || node.Op == token.NEQ) &&
				!isConstantEpochOperand(node.X) && !isConstantEpochOperand(node.Y) &&
				(namesEpoch(node.X) || namesEpoch(node.Y)) {
				info.comparesEpochs = true
			}
		case *ast.CallExpr:
			name, pkg := epochCallName(node)
			switch {
			case pkg == "repochange" && (name == "EpochCurrent" || name == "EpochCurrentByKey"):
				info.comparesEpochs = true
			case pkg == "repochange" && (name == "CredentialEpochCurrent" || name == "CredentialEpochCurrentByKey"):
				info.comparesCredEpochs = true
			case pkg == "repochange" && (name == "Coverage" || name == "DirWatched"):
				info.consultsCatalog = true
			case pkg == "repochange" && name == "CredentialCoverage":
				info.consultsCred = true
			case name != "":
				info.calls = append(info.calls, name)
			}
		}
		return true
	})
	return info
}

// coverageConsultingFuncs follows local calls and unambiguous cross-package names
// to catalog coverage (Coverage/DirWatched) and credential coverage (CredentialCoverage)
// separately so catalog coverage cannot substitute for credential coverage.
func coverageConsultingFuncs(funcs []*epochFunc) (consultsCatalog, consultsCred map[*epochFunc]bool) {
	byPkg := map[string]*epochFunc{}
	byName := map[string][]*epochFunc{}
	for _, fn := range funcs {
		byPkg[fn.pkg+"."+fn.name] = fn
		byName[fn.name] = append(byName[fn.name], fn)
	}
	resolve := func(from *epochFunc, callee string) *epochFunc {
		if target, ok := byPkg[from.pkg+"."+callee]; ok {
			return target
		}
		if candidates := byName[callee]; len(candidates) == 1 {
			return candidates[0]
		}
		return nil
	}
	consultsCatalog = map[*epochFunc]bool{}
	consultsCred = map[*epochFunc]bool{}
	for _, fn := range funcs {
		if fn.consultsCatalog {
			consultsCatalog[fn] = true
		}
		if fn.consultsCred {
			consultsCred[fn] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for _, fn := range funcs {
			for _, callee := range fn.calls {
				target := resolve(fn, callee)
				if target == nil {
					continue
				}
				if !consultsCatalog[fn] && consultsCatalog[target] {
					consultsCatalog[fn] = true
					changed = true
				}
				if !consultsCred[fn] && consultsCred[target] {
					consultsCred[fn] = true
					changed = true
				}
			}
		}
	}
	return consultsCatalog, consultsCred
}

func epochCallName(call *ast.CallExpr) (name, pkg string) {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return fun.Name, ""
	case *ast.SelectorExpr:
		if id, ok := fun.X.(*ast.Ident); ok {
			return fun.Sel.Name, id.Name
		}
		return fun.Sel.Name, ""
	}
	return "", ""
}

// Presence checks do not compare observation generations. In particular, a
// parsed Unix timestamp pointer being non-nil says nothing about watch freshness.
func isConstantEpochOperand(expr ast.Expr) bool {
	expr = ast.Unparen(expr)
	if _, ok := expr.(*ast.BasicLit); ok {
		return true
	}
	ident, ok := expr.(*ast.Ident)
	return ok && ident.Name == "nil"
}

// namesEpoch ignores package qualifiers when identifying epoch operands.
func namesEpoch(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SelectorExpr:
			if strings.Contains(strings.ToLower(node.Sel.Name), "epoch") {
				found = true
				return false
			}
			if _, isPkg := node.X.(*ast.Ident); isPkg {
				return false
			}
		case *ast.Ident:
			if strings.Contains(strings.ToLower(node.Name), "epoch") {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

// epochTrustExemptions compare epochs that are not watch-observation freshness.
var epochTrustExemptions = []invariants.Exemption{
	{Key: "internal/app/sessions/credential_index.go:nextLocked", Reason: "consults repochange.CredentialCoverage through the index's injected coverage func sampled before acquiring i.mu"},
	{Key: "internal/app/sessions/credential_index_roots.go:sameSampledCoverage", Reason: "compares CredentialWatchCoverage.LossEpoch between two sampled coverage snapshots to detect health changes during multi-root sampling"},
	{Key: "internal/app/sessions/credential_index.go:nextStreamStepLocked", Reason: "helper called solely from nextLocked after verifying sampled CredentialWatchCoverage via coverageInvalid"},
	{Key: "internal/app/sessions/credential_index.go:nextStreamStepLocked#credential", Reason: "helper called solely from nextLocked after verifying sampled CredentialWatchCoverage via coverageInvalid"},
	{Key: "internal/app/sessions/credential_index_batch.go:enqueue", Reason: "deduplicates identical epoch deliveries in a pending batch; does not trust epoch equality for freshness"},
	{Key: "internal/app/sessions/credential_index_batch.go:recordOverflowEpoch", Reason: "updates high-water epoch cut on pending batch overflow; does not trust epoch equality for freshness"},
	{Key: "internal/app/sessions/credential_index_batch.go:discardUpTo", Reason: "discards pre-cut queued events during a fresh full scan cut; does not trust epoch equality for freshness"},
	{Key: "internal/app/sessions/credential_index_coverage.go:currentLocked", Reason: "consults repochange.CredentialCoverage through the index's injected coverage func sampled before acquiring i.mu"},
	{Key: "internal/app/sessions/credential_index_coverage.go:currentLocked#credential", Reason: "consults repochange.CredentialCoverage through the index's injected coverage func sampled before acquiring i.mu"},
	{Key: "internal/app/sessions/credential_index_coverage.go:coverageInvalid", Reason: "evaluates CredentialWatchCoverage.LossEpoch on a sampled CredentialWatchCoverage snapshot; does not trust worktree epoch equality"},
	{Key: "internal/app/sessions/credential_index_coverage.go:scanLossOccurred", Reason: "checks CredentialWatchCoverage.LossEpoch delta across a scan; does not trust worktree epoch equality"},
	{Key: "internal/briefingstore/store.go:checkEpoch", Reason: "compares SQLite briefing cache_epoch invalidation counter, not filesystem watch state"},
	{Key: "internal/briefingstore/targets.go:Resolve", Reason: "compares SQLite briefing cache_epoch invalidation counter, not filesystem watch state"},
	{Key: "internal/browser/timeline_record.go:sampleRegions", Reason: "compares in-page DOM geometry counter, not filesystem watch state"},
	{Key: "internal/editordoc/agent_presence.go:anchorSpans", Reason: "compares CRDT document replica identity epoch, not filesystem watch state"},
	{Key: "internal/editordoc/replica_commit.go:SubmitReplica", Reason: "compares CRDT replica identity epoch, not filesystem watch state"},
	{Key: "internal/editordoc/replica_commit.go:acceptReplica", Reason: "compares CRDT replica identity epoch, not filesystem watch state"},
	{Key: "internal/editordoc/service.go:projectionVector", Reason: "compares retained CRDT replica identity to select a differential update; source freshness is established by the observed document open"},
	{Key: "internal/editordoc/rewind_semantic.go:semanticRewindUndos", Reason: "compares retained CRDT identity epochs"},
	{Key: "internal/sourceledger/publication_authorship.go:recordPublicationAuthorship", Reason: "compares CRDT identity epochs on retained document versions, not filesystem observation freshness"},
	{Key: "internal/sourceledger/recorded_text_authors.go:recordedTextAuthors", Reason: "compares CRDT identity epochs on immutable retained versions, not filesystem observation freshness"},
	{Key: "internal/sourceledger/recorded_text_edits.go:recordedTextEdits", Reason: "compares CRDT identity epochs on immutable retained versions, not filesystem observation freshness"},
	{Key: "internal/app/sessions/credential_index_coverage.go:canSuppressOpeningLocked", Reason: "helper called solely from nextLocked on a sampled CredentialWatchCoverage snapshot to verify opening provenance"},
	{Key: "internal/app/sessions/credential_index_coverage.go:proofStillValidLocked", Reason: "helper called solely from confirmAwaitStructuralProof and projectCurrent on a post-probe resampled CredentialWatchCoverage snapshot after verifying coverageInvalid"},
	{Key: "internal/app/sessions/credential_index_roots.go:containsValidProof", Reason: "matches an already-verified pendingIrrelevantProof entry within projectCurrent after post-probe coverage resampling"},
	{Key: "internal/repochange/bus.go:publicationAfter", Reason: "looks up an in-flight notification on one change stream in the current process; cache consumers separately verify observation coverage"},
	{Key: "internal/repochange/credential_epoch.go:CredentialEpochCurrentByKey", Reason: "the pre-resolved-key credential-stream primitive itself; coverage is a separate question its callers ask"},
	{Key: "internal/repochange/credential_epoch.go:CredentialPublicationAfterByKey", Reason: "looks up an in-flight credential-only notification in the current process; cache consumers separately verify credential observation coverage"},
	{Key: "internal/repochange/debounce.go:NotifyOpeningResync", Reason: "records opening epoch reservation and gaps in a notification batch; cache consumers separately verify observation coverage"},
	{Key: "internal/repochange/debounce.go:NotifyWorktreeChangesWithCause", Reason: "records gaps in a notification batch; cache consumers separately verify observation coverage"},
	{Key: "internal/repochange/debounce.go:pendingChangesAfterByKey", Reason: "inspects active debounced generations strictly after since; callers separately verify observation coverage"},
	{Key: "internal/repochange/opening_provenance.go:PureOpening", Reason: "verifies boot identity consistency on an event's opening provenance; cache consumers separately verify observation coverage"},
	{Key: "internal/repochange/epoch_continuity.go:ContiguousAfter", Reason: "checks event stream continuity; consumers separately verify observation coverage"},
	{Key: "internal/repochange/notify.go:EpochCurrent", Reason: "the primitive itself; coverage is a separate question its callers ask"},
	{Key: "internal/repochange/notify.go:EpochCurrentByKey", Reason: "the pre-resolved-key primitive itself; coverage is a separate question its callers ask"},
	{Key: "internal/repochange/publication.go:PublicationAfterByKey", Reason: "looks up an in-flight notification in the current process; cache consumers separately verify observation coverage"},
	{Key: "internal/sourcecatalog/refresh.go:buildRoot", Reason: "the comparison rejects a catalog build whose tree moved under it; it reuses nothing, and any consumer of the stamped generation is the one that must trust it"},
	{Key: "internal/sourcecatalog/directory_collection.go:collectDirectoryObservation", Reason: "reuses a listing only when the directory's fresh stat stamp also matches, which holds whether or not a watch covered the directory"},
	{Key: "internal/sourcecatalog/store_core.go:settleEpoch", Reason: "records the epoch a completed pass observed and queues known concurrent changes; openStore owns reuse and consults coverage with a bounded validation age"},
	{Key: "internal/sourceledger/inventory.go:InventoryState", Reason: "reports whether the completed inventory matches the requested one; the decision to refresh belongs to EnsureInventory, which consults coverage"},
}
