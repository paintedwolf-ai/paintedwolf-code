package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants/catalogload"
)

const (
	workflowPack = configRoot + "packs/painted-wolf/"
	workflowDir  = platformPack + "workflows/"
	manifestHead = "id: demo\nversion: 1.0.0\nrequest: {question: Start}\n"
)

func TestTopologyInputs(t *testing.T) {
	const dir = workflowDir + "_topologies/"
	const mode = "id: example\npattern: pack\nworkspace_mode: "
	const pack = "id: pack-probe\npattern: pack\npack:\n  count: "
	checkInputs(t, catalogload.Family, []inputPair{
		catalogPair("bundled-topologies-load-with-a-known-workspace-mode", dir+"example.yaml", 1, "example.yaml", mode+"unknown", mode+"shared", nil),
		catalogPair("bundled-fan-out-and-pack-topologies-load", dir+"pack-probe.yaml", 4, "pack-probe", pack+"2", pack+"3", map[string]string{
			dir + "fan-out-recon.yaml":                             "id: fan-out-recon\npattern: fan_out\nfan_out: {subtasks: [a, b, c], max_workers: 3}",
			dir + "default-pipeline.yaml":                          "id: default-pipeline\npattern: pipeline",
			workflowPack + "bugbash/workflows/bugbash/workflow.yaml": manifestHead + "topology: default-pipeline\nphases: [{id: work, activity_label: Working}]",
		}),
	})
}
