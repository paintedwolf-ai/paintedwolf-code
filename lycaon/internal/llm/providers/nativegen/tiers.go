package nativegen

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/modelstore"
	"github.com/lycaon/lycaon/pkg/api"
)

type tierMemory struct {
	minimum, recommended, workingSet uint64
}

type tier struct {
	id, shortName, name, description string
	unified, discrete                tierMemory
}

type tierMemorySpec struct {
	MinimumBytes     uint64 `json:"minimum_bytes"`
	RecommendedBytes uint64 `json:"recommended_bytes"`
	WorkingSetBytes  uint64 `json:"working_set_bytes"`
}

type tierSpec struct {
	ID          string         `json:"id"`
	ShortName   string         `json:"short_name"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Unified     tierMemorySpec `json:"unified"`
	Discrete    tierMemorySpec `json:"discrete"`
}

//go:embed tiers.json
var tiersJSON []byte

var tiers = loadTiers()

func loadTiers() []tier {
	var specs []tierSpec
	if err := json.Unmarshal(tiersJSON, &specs); err != nil {
		panic(fmt.Sprintf("nativegen: decode tiers.json: %v", err))
	}
	if len(specs) == 0 {
		panic("nativegen: tiers.json must declare at least one tier")
	}
	seenIDs := make(map[string]struct{}, len(specs))
	seenShort := make(map[string]struct{}, len(specs))
	out := make([]tier, 0, len(specs))
	for _, s := range specs {
		if s.ID == "" || strings.TrimSpace(s.ID) != s.ID {
			panic(fmt.Sprintf("nativegen: invalid tier id %q", s.ID))
		}
		if s.ShortName == "" || strings.TrimSpace(s.ShortName) != s.ShortName {
			panic(fmt.Sprintf("nativegen: invalid tier short_name %q for %q", s.ShortName, s.ID))
		}
		if _, dup := seenIDs[s.ID]; dup {
			panic(fmt.Sprintf("nativegen: duplicate tier id %q", s.ID))
		}
		if _, dup := seenShort[s.ShortName]; dup {
			panic(fmt.Sprintf("nativegen: duplicate tier short_name %q", s.ShortName))
		}
		seenIDs[s.ID] = struct{}{}
		seenShort[s.ShortName] = struct{}{}
		out = append(out, tier{
			id:          s.ID,
			shortName:   s.ShortName,
			name:        s.Name,
			description: s.Description,
			unified: tierMemory{
				minimum:     s.Unified.MinimumBytes,
				recommended: s.Unified.RecommendedBytes,
				workingSet:  s.Unified.WorkingSetBytes,
			},
			discrete: tierMemory{
				minimum:     s.Discrete.MinimumBytes,
				recommended: s.Discrete.RecommendedBytes,
				workingSet:  s.Discrete.WorkingSetBytes,
			},
		})
	}
	if out[0].id != DefaultModelID {
		panic(fmt.Sprintf("nativegen: tiers.json first tier %q != DefaultModelID %q", out[0].id, DefaultModelID))
	}
	return out
}

//go:embed release-pins.json
var releasePins []byte

func compiledPins() []modelstore.ModelPin {
	var pins []modelstore.ModelPin
	if err := json.Unmarshal(releasePins, &pins); err != nil {
		panic(err)
	}
	return pins
}

func KnownModel(id string) bool {
	for _, t := range tiers {
		if t.id == id {
			return true
		}
	}
	return false
}

func (p *Runtime) pin(model string) (modelstore.ModelPin, bool) {
	for _, pin := range p.config.Pins {
		if pin.Model == model && pin.Device == p.config.Backend {
			return pin, true
		}
	}
	return modelstore.ModelPin{}, false
}

func (p *Runtime) ModelTiers() []api.LocalModelTier {
	out := make([]api.LocalModelTier, 0, len(tiers))
	best := -1
	for _, t := range tiers {
		requirements := t.unified
		if p != nil && p.config.Backend == "vulkan" && !p.config.UnifiedMemory {
			requirements = t.discrete
			requirements.minimum = max(requirements.minimum, requirements.workingSet+p.config.DecisionDeviceBytes)
		}
		row := api.LocalModelTier{ID: t.id, DisplayName: t.name, Description: t.description, MinMemoryBytes: int(requirements.minimum)} // #nosec G115 -- The memory plan fits the supported 64-bit hosts.
		if p != nil {
			pin, ok := p.pin(t.id)
			row.DownloadBytes = int(pin.TotalBytes)
			row.DownloadAvailable = ok
			if p.config.DeviceMemory != nil && p.config.HostMemory != nil {
				capacity := p.config.DeviceMemory.Snapshot().CapacityBytes
				if p.config.UnifiedMemory {
					capacity = min(capacity, p.config.HostMemory.Snapshot().CapacityBytes)
				}
				row.Eligible = p.config.PhysicalBytes >= requirements.minimum && capacity >= requirements.workingSet
				if row.Eligible && p.config.PhysicalBytes >= requirements.recommended {
					best = len(out)
				}
			}
		}
		out = append(out, row)
	}
	if best >= 0 {
		out[best].Recommended = true
	}
	return out
}

func (p *Runtime) seedModel() string {
	if p.config.SeedDirectory == "" {
		return ""
	}
	slot, err := modelstore.BundleSlot(p.lifetime, p.config.SeedDirectory)
	if err != nil || slot.Device != p.config.Backend || !KnownModel(slot.Model) {
		return ""
	}
	return slot.Model
}
