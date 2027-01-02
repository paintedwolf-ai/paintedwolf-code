package prompts

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

const (
	// CoordinatorProfileID is the bundled coordinator tool profile id.
	CoordinatorProfileID = "coordinator"
)

type CoordinatorPathScopeData struct {
	ReadGlobs  []string
	WriteGlobs []string
}

// coordinatorPathScopes are the scopes the boundary enforces on a coordinator
// turn: the profile's own, with product writes where the surface admits them.
func coordinatorPathScopes(profiles []sandbox.ToolProfile, surfaceID string) (CoordinatorPathScopeData, error) {
	scopes, err := CoordinatorPathScopesFromProfiles(profiles)
	if err != nil || !toolcontract.SurfaceAdmitsProductWrites(surfaceID) {
		return scopes, err
	}
	reg, err := sandbox.LoadPathScopes()
	if err != nil {
		return CoordinatorPathScopeData{}, err
	}
	writeScope, ok := reg[toolcontract.CoordinatorProductWriteScope]
	if !ok {
		return CoordinatorPathScopeData{}, fmt.Errorf("missing path scope %q", toolcontract.CoordinatorProductWriteScope)
	}
	scopes.WriteGlobs = slices.Sorted(slices.Values(writeScope.Write))
	return scopes, nil
}

// CoordinatorPathScopesFromProfiles finds the coordinator profile in profiles.
func CoordinatorPathScopesFromProfiles(profiles []sandbox.ToolProfile) (CoordinatorPathScopeData, error) {
	for _, p := range profiles {
		if p.ID != CoordinatorProfileID {
			continue
		}
		return coordinatorPathScopesFromProfile(p), nil
	}
	return CoordinatorPathScopeData{}, fmt.Errorf("tool profile %q not found", CoordinatorProfileID)
}

func coordinatorPathScopesFromProfile(p sandbox.ToolProfile) CoordinatorPathScopeData {
	readGlobs := append([]string(nil), p.ReadGlobs...)
	sort.Strings(readGlobs)
	writeGlobs := append([]string(nil), p.WriteGlobs...)
	sort.Strings(writeGlobs)
	return CoordinatorPathScopeData{
		ReadGlobs:  readGlobs,
		WriteGlobs: writeGlobs,
	}
}

// LoadCoordinatorSurfaceCard returns the surface banner copy and whether the
// surface publishes text accompanying tool calls.
func LoadCoordinatorSurfaceCard(surfaceID string) (SurfaceCard, error) {
	row, err := loadCoordinatorSurfaceRow(surfaceID)
	if err != nil {
		return SurfaceCard{}, err
	}
	return SurfaceCard{
		Label:         strings.TrimSpace(row.Card.Label),
		Rule:          strings.TrimSpace(row.Card.Rule),
		PublishesText: row.PublishesMidTurnText,
	}, nil
}

func loadCoordinatorSurfaceRow(surfaceID string) (surfacecatalog.Surface, error) {
	surfaceID = strings.TrimSpace(surfaceID)
	if surfaceID == "" {
		return surfacecatalog.Surface{}, fmt.Errorf("empty surface id")
	}
	catalog, err := surfacecatalog.Load()
	if err != nil {
		return surfacecatalog.Surface{}, err
	}
	return catalog.Surface(surfaceID)
}

// MergeCoordinatorKickVarsForTools answers tool facts from the tools the next
// model call can reach.
func MergeCoordinatorKickVarsForTools(into map[string]any, reader Reader) error {
	if into == nil {
		return fmt.Errorf("nil template vars map")
	}
	occurrence := make(map[string]any, len(into))
	for k, v := range into {
		if !IsDeclaredOrReservedReaderFact(k) {
			occurrence[k] = v
		}
	}
	merged, err := Vars(reader, occurrence)
	if err != nil {
		return err
	}
	for k, v := range merged {
		if _, exists := into[k]; !exists || !IsDeclaredOrReservedReaderFact(k) {
			into[k] = v
		}
	}
	spawn.RefreshSizingHintVars(into)
	return nil
}

// clearSkillRosterWithoutSkillsRead drops the catalog when the surface lacks skills_read.
func clearSkillRosterWithoutSkillsRead(into map[string]any) {
	if readable, ok := ReaderFamilyProfileHas.ReadMember(into, "skills_read"); ok && readable {
		return
	}
	delete(into, "agent_skills")
}
