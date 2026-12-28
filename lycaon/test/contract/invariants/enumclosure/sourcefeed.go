package enumclosure

import (
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/paintedwolf-ai/snib/arch"
)

const sourcefeedDir = "internal/sourcefeed"

type emitSite struct{ dir, function, call string }

var userMutationSites = []emitSite{
	{"internal/projectsource", "commitSourceMutationTxWithCache", "EmitBatchTx"},
	{"internal/projectsource", "sourceSettlement.commitWithoutStore", "EmitBatch"},
}

var emitterSites = map[sourcefeed.EmitDoor][]emitSite{
	sourcefeed.DoorAgentMutation: {
		{"internal/tools/native", "commitAgentMutationTx", "EmitTx"},
		{"internal/tools/native", "commitAgentMutationWithoutStore", "Emit"},
		{"internal/projectsource", "sourceSettlement.commitPreparedRows", "EmitBatchTx"},
	},
	sourcefeed.DoorEditorSave:      {{"internal/editordoc", "saveCommitter.commit", "EmitTx"}},
	sourcefeed.DoorWorkerPromotion: {{"internal/worker", "SQLStore.CommitPromotion", "EmitBatchTx"}},
	sourcefeed.DoorUserPut:         userMutationSites,
	sourcefeed.DoorUserPost:        userMutationSites,
	sourcefeed.DoorRename:          userMutationSites,
	sourcefeed.DoorDelete:          userMutationSites,
	sourcefeed.DoorCopy:            userMutationSites,
	sourcefeed.DoorReplaceApply:    userMutationSites,
}

var emitDoorRule = invariants.Invariant{
	Name:    "source-feed-doors-have-emit-sites",
	Claim:   "Source feed doors have emit sites.",
	Anchors: emitDoorAnchors(),
	Check:   checkEmitDoors,
}

func emitDoorAnchors() []invariants.Anchor {
	anchors := []invariants.Anchor{invariants.Decl(sourcefeedDir, "EmitDoor")}
	seen := map[emitSite]bool{}
	for _, door := range sortedKeys(emitterSites) {
		for _, site := range emitterSites[door] {
			if !seen[site] {
				anchors = append(anchors, invariants.Func(site.dir, site.function))
				seen[site] = true
			}
		}
	}
	return anchors
}

func emitSiteIdentity(module string, site emitSite) invariants.Identity {
	pkg := module + "/" + site.dir
	if recv, name, ok := strings.Cut(site.function, "."); ok {
		return invariants.Identity{Pkg: pkg, Recv: recv, Name: name}
	}
	return invariants.Identity{Pkg: pkg, Name: site.function}
}

func checkEmitDoors(r *invariants.Run) {
	module := r.Go().Module
	feedPkg := r.TypedPackage(sourcefeedDir).Types.Path()
	byCall := map[string][]invariants.Identity{}
	seenByCall := map[string]map[invariants.Identity]bool{}
	var registered []string
	for _, door := range sortedKeys(emitterSites) {
		registered = append(registered, string(door))
		sites := emitterSites[door]
		r.Expect(len(sites), "emit sites for "+string(door))
		for _, site := range sites {
			id := emitSiteIdentity(module, site)
			if seenByCall[site.call] == nil {
				seenByCall[site.call] = map[invariants.Identity]bool{}
			}
			if !seenByCall[site.call][id] {
				seenByCall[site.call][id] = true
				byCall[site.call] = append(byCall[site.call], id)
			}
		}
	}
	callNames := make([]string, 0, len(byCall))
	for callName := range byCall {
		callNames = append(callNames, callName)
	}
	sort.Strings(callNames)
	for _, callName := range callNames {
		arch.RequireCalls(r, "emit_"+strings.ToLower(callName), byCall[callName], invariants.Identity{Pkg: feedPkg, Name: callName})
	}

	declaredItems := r.StringConstants(sourcefeedDir, "EmitDoor", invariants.Value)
	r.Expect(len(declaredItems), "declared source-feed doors")
	for _, item := range declaredItems {
		key := item.Key()
		family, operation, ok := strings.Cut(key, ".")
		if !ok || family == "" || operation == "" {
			r.Report(invariants.ID{Call: "check", Finding: "violation", Key: key}, "source-feed door %q must contain a door family and operation", key)
		}
	}
	var registeredItems []invariants.Item
	for _, k := range registered {
		registeredItems = append(registeredItems, invariants.InputItem(invariants.InputSite{File: "lycaon/test/contract/invariants/enumclosure/sourcefeed.go", Key: k}))
	}
	r.ExactCoverage("emit_doors",
		invariants.Side{Name: "declared source-feed doors", Items: declaredItems},
		invariants.Side{Name: "registered emit sites", Items: registeredItems},
	)
}
