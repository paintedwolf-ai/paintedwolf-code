package workflowvalidate

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
	"github.com/lycaon/lycaon/internal/workflowdiag"
	"github.com/lycaon/lycaon/pkg/api"
)

func checkLeaveability(m workflowdef.Manifest) []api.ComposeValidationError {
	var out []api.ComposeValidationError
	surfaces, err := surface.CompileToolPlans(1)
	if err != nil {
		out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("load_error"), "surfaces",
			map[string]any{"detail": err.Error()}))
		return out
	}
	coordinatorWrites, err := coordinatorRecordWrites()
	if err != nil {
		out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("load_error"), "tool_profiles",
			map[string]any{"detail": err.Error()}))
		return out
	}
	topoStages := map[string]map[string]struct{}{}
	fanOutProfile := ""
	if tid := strings.TrimSpace(m.Topology); tid != "" {
		stages, profile, err := loadTopologyDispatch(tid)
		if err != nil {
			out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("topology_missing"), "topology",
				map[string]any{"topology": tid}))
		} else {
			topoStages[tid] = stages
			fanOutProfile = profile
		}
	}

	for _, p := range m.PhaseDefs {
		binding, err := workflowdef.ResolveSurfaceBinding(m, p.ID, m.ID)
		if err != nil {
			continue
		}
		surfID := strings.TrimSpace(binding.CoordinatorSurface)
		var writes map[string]bool
		if slices.Contains(surfaces[surfID].AddressableNames(), toolcontract.ToolCommand) {
			writes = coordinatorWrites
		}
		out = append(out, workflowvalidation.ValidateSurfaceExit(m, p, surfID, writes)...)
		out = append(out, workflowvalidation.ValidatePhaseSpawnRoster(m, p, surfID, fanOutProfile)...)

		bind := strings.TrimSpace(p.BindTopologyStage)
		if bind != "" {
			tid := strings.TrimSpace(m.Topology)
			stages, ok := topoStages[tid]
			if !ok {
				out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("topology_missing"),
					fmt.Sprintf("phases[%s].bind_topology_stage", p.ID),
					map[string]any{"topology": tid}))
			} else if len(stages) > 0 {
				// Pipeline bindings name a declared stage.
				if _, ok := stages[bind]; !ok {
					out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("topology_bind_unknown"),
						fmt.Sprintf("phases[%s].bind_topology_stage", p.ID),
						map[string]any{"phase": p.ID, "stage": bind, "topology": tid}))
				}
			}
		}
		for _, g := range p.Gates {
			if vocabulary.PropertiesOf(g).BindsTopologyStage && bind == "" {
				out = append(out, workflowdiag.EmitDefault(workflowdiag.MustCode("topology_stage_complete_unbound"),
					fmt.Sprintf("phases[%s].gates", p.ID),
					map[string]any{"phase": p.ID}))
			}
		}
	}
	return out
}

// coordinatorRecordWrites are the record operations of the coordinator's tool
// profile.
func coordinatorRecordWrites() (map[string]bool, error) {
	profiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		return nil, err
	}
	for _, profile := range profiles {
		if profile.ID == orchestration.ProfileCoordinator {
			return profile.WriteOperations(), nil
		}
	}
	return nil, fmt.Errorf("no tool profile %q", orchestration.ProfileCoordinator)
}

// loadTopologyDispatch returns pipeline stages and the dispatched worker.
func loadTopologyDispatch(topologyID string) (map[string]struct{}, string, error) {
	catalog, err := extpacks.CatalogForConsumers()
	if err != nil {
		return nil, "", err
	}
	spec, err := orchestration.TopologySpecForID(catalog, topologyID)
	if err != nil {
		return nil, "", err
	}
	out := map[string]struct{}{}
	if spec.Pipeline != nil {
		for _, s := range spec.Pipeline.Stages {
			if n := strings.TrimSpace(s.Name); n != "" {
				out[n] = struct{}{}
			}
		}
	}
	profile := ""
	if spec.FanOut != nil {
		profile = strings.TrimSpace(spec.FanOut.ProfileID)
	}
	return out, profile, nil
}
