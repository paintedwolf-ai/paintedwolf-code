package catalogload

import (
	"strings"

	"github.com/paintedwolf-ai/snib"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/orchestration"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

const topologyDir = "lycaon/config/packs/painted-wolf/platform/workflows/_topologies"

var topology = []invariants.Invariant{{
	Name:    "bundled-topologies-load-with-a-known-workspace-mode",
	Claim:   "Each shipped topology must parse and declare a supported workspace mode.",
	Anchors: []invariants.Anchor{invariants.Dir(topologyDir)},
	Check: func(r *invariants.Run) {
		dir := extpacks.OnDisk(r.Path(topologyDir))
		entries, err := dir.List()
		r.Must(err)
		selected := 0
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
				continue
			}
			selected++
			site := snib.InputSite{File: topologyDir + "/" + e.Name(), Line: 1, Key: e.Name()}
			spec, err := orchestration.LoadTopologyFromFile(dir.Join(e.Name()))
			if err != nil {
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s: %v", e.Name(), err)
				continue
			}
			switch spec.WorkspaceMode {
			case orchestration.WorkspaceShared, orchestration.WorkspaceIsolated:
			default:
				r.ReportInput(site, invariants.ID{Call: "check", Finding: "violation", Key: site.Key}, "%s: unknown workspace_mode %q", e.Name(), spec.WorkspaceMode)
			}
		}
		r.Expect(selected, "bundled topologies")
	},
}, {
	Name:  "bundled-fan-out-and-pack-topologies-load",
	Claim: "The shipped recon, probe and bugbash topology declarations must match their respective manifests.",
	Anchors: []invariants.Anchor{
		invariants.File(topologyDir + "/fan-out-recon.yaml"), invariants.File(topologyDir + "/pack-probe.yaml"),
		invariants.File(topologyDir + "/default-pipeline.yaml"),
	},
	Check: func(r *invariants.Run) {
		fan, err := orchestration.LoadTopologyFromFile(extpacks.OnDisk(r.Path(topologyDir + "/fan-out-recon.yaml")))
		r.Must(err)
		if fan.Pattern != orchestration.TopologyFanOut || fan.FanOut == nil || len(fan.FanOut.Subtasks) < 3 ||
			fan.FanOut.ProfileID != orchestration.ProfilePathExplorer {
			r.ReportInput(snib.InputSite{File: topologyDir + "/fan-out-recon.yaml", Line: 1, Key: "fan-out-recon"}, invariants.ID{Call: "check", Finding: "violation", Key: "fan-out-recon"}, "fan-out-recon is not a path-explorer fan-out of at least three subtasks: %+v", fan)
		}
		pack, err := orchestration.LoadTopologyFromFile(extpacks.OnDisk(r.Path(topologyDir + "/pack-probe.yaml")))
		r.Must(err)
		if pack.Pattern != orchestration.TopologyPack || pack.Pack == nil || pack.Pack.Count != 3 {
			r.ReportInput(snib.InputSite{File: topologyDir + "/pack-probe.yaml", Line: invariants.YAML(r, topologyDir+"/pack-probe.yaml").Child(r, "pack").Node.Line, Key: "pack-probe"}, invariants.ID{Call: "check", Finding: "violation", Key: "pack-probe"}, "pack-probe is not a pack of three: %+v", pack)
		}
		bugbash, err := workflowdef.LoadManifestFromFile(r.Path("lycaon/config/packs/painted-wolf/bugbash/workflows/bugbash/workflow.yaml"))
		r.Must(err)
		if bugbash.Topology == "" {
			r.ReportInput(snib.InputSite{File: "lycaon/config/packs/painted-wolf/bugbash/workflows/bugbash/workflow.yaml", Line: 1, Key: "bugbash"}, invariants.ID{Call: "check", Finding: "violation", Key: "bugbash"}, "the bugbash workflow names no topology")
		} else {
			r.Bytes(topologyDir + "/" + bugbash.Topology + ".yaml")
		}
	},
}}
