package extpacks

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/contributionkind"
	"github.com/lycaon/lycaon/internal/oardraft"
)

// NextStepsKindRoot holds the host catalog of reachable steps, one file per rule.
const NextStepsKindRoot = "host/next-steps"

// NextStepsUnitID returns the catalog unit for a rule code.
func NextStepsUnitID(code string) string { return NextStepsKindRoot + "/" + code }

// Kind roots that other packages name directly.
const (
	WorkflowsKindRoot   = "workflows"
	AgentsKindRoot      = "agents"
	CommandsKindRoot    = ContributionRootPrefix + contributionkind.Command
	KeybindingsKindRoot = ContributionRootPrefix + contributionkind.Keybinding
	ThemesKindRoot      = ContributionRootPrefix + contributionkind.Theme
)

// ContributionRootPrefix namespaces the declarative contribution kind roots.
const ContributionRootPrefix = contributionkind.RootPrefix

// ProviderSeparator is excluded from pack ids, making scoped unit ids unambiguous.
const ProviderSeparator = ":"

// ProviderScoped identifies unit kinds namespaced by their providing pack.
func ProviderScoped(kindRoot string) bool {
	return kindRootByName[kindRoot].ProviderScoped
}

// GuidanceGateFeedbackDir is shared by unit naming and feedback loading.
const GuidanceGateFeedbackDir = "gate-feedback"

// GateFeedbackUnitIDPrefix namespaces the gate-feedback provide units.
const GateFeedbackUnitIDPrefix = "guidance/" + GuidanceGateFeedbackDir + "/"

// ProjectScopeClass is how a kind root may participate when a project enables a pack.
type ProjectScopeClass uint8

const (
	ScopeShared ProjectScopeClass = iota + 1
	ScopeAdditive
	ScopeDeviceOnly
)

// String returns the stable docs token for a project-scope class.
func (c ProjectScopeClass) String() string {
	switch c {
	case ScopeShared:
		return "shared"
	case ScopeAdditive:
		return "additive"
	case ScopeDeviceOnly:
		return "device_only"
	default:
		return ""
	}
}

// UnitKindRoots returns the inventoried pack roots.
func UnitKindRoots() []string {
	roots := make([]string, 0, len(kindRoots))
	for _, spec := range kindRoots {
		roots = append(roots, spec.Root)
	}
	return roots
}

// ProjectScope returns the project-scope class for a kind root, or 0 if unknown.
func ProjectScope(kindRoot string) ProjectScopeClass {
	return kindRootByName[kindRoot].Scope
}

// ProjectDisableAllowed preserves device rules for additive kinds.
func ProjectDisableAllowed(kindRoot string, deviceResolved bool) bool {
	class := ProjectScope(kindRoot)
	return class == ScopeShared || (class == ScopeAdditive && !deviceResolved)
}

// KindRootForUnitID returns the matching inventory root, or empty for unknown roots.
func KindRootForUnitID(rel string) string {
	rel = strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(rel)), "/")
	best := ""
	for _, spec := range kindRoots {
		if rel != spec.Root && !strings.HasPrefix(rel, spec.Root+"/") {
			continue
		}
		if len(spec.Root) > len(best) {
			best = spec.Root
		}
	}
	return best
}

// Inventory roots distinguish unit ids from pack ids in disable lists.
func isUnitID(id string) bool {
	id = strings.TrimSpace(id)
	if !strings.Contains(id, "/") {
		return false
	}
	return KindRootForUnitID(id) != ""
}

// InventoryPack assigns stable unit ids across a pack tree.
func InventoryPack(p Pack, man Manifest) (PackContent, error) {
	pc := PackContent{
		Pack:     p,
		Manifest: man,
		Kind:     PackKindStock,
	}
	if err := validatePackYAMLConsumption(p); err != nil {
		return pc, err
	}
	var units []InventoriedUnit
	var diags []Diagnostic
	for _, spec := range kindRoots {
		kind := spec.Root
		dir := p.Root.Join(strings.Split(kind, "/")...)
		if !dir.IsDir() {
			continue
		}
		err := dir.Walk(func(at Source, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.IsDir() {
				base := info.Name()
				// Nested dependency trees do not define units.
				if base == ".git" || base == "vendor" || base == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			name := info.Name()
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
				return nil
			}
			rel := at.RelTo(p.Root)
			if rel == "" {
				return nil
			}
			id := UnitIDFor(p.ID, rel)
			if id == "" {
				return nil
			}
			if !info.Mode().IsRegular() {
				diags = append(diags, Diagnostic{
					Code:   DiagUnitNotRegular,
					UnitID: id,
					PackID: p.ID,
					Message: fmt.Sprintf("unit %s is not a regular file (%s); pack units must be regular files",
						id, info.Mode().Type()),
				})
				return nil
			}
			data, err := at.Read()
			if err != nil {
				return fmt.Errorf("read %s: %w", at, err)
			}
			unit, diag, ok, err := prepareInventoriedUnit(p.ID, id, kind, at, data)
			if err != nil {
				return err
			}
			if diag != nil {
				diags = append(diags, *diag)
			}
			if ok {
				units = append(units, unit)
			}
			return nil
		})
		if err != nil {
			return pc, err
		}
	}
	sort.Slice(units, func(i, j int) bool { return units[i].ID < units[j].ID })
	if err := validateUniqueUnitIDs(p.ID, units); err != nil {
		return pc, err
	}
	pc.Units = units
	pc.Diagnostics = diags
	return pc, nil
}

// prepareInventoriedUnit upgrades OAR policy candidates and resolves declared
// policy identity so direct and locked pack readers produce one unit identity.
func prepareInventoriedUnit(packID, id, kind string, at Source, data []byte) (InventoriedUnit, *Diagnostic, bool, error) {
	if spec, ok := kindRootByName[kind]; ok && spec.UpgradesOAR {
		upgraded, _, err := oardraft.Upgrade(data)
		if err != nil {
			diag := Diagnostic{
				Code: DiagPolicyCandidateRefused, UnitID: id, PackID: packID,
				Message: fmt.Sprintf("%s: %v; run `pw rules upgrade` and finish the rule by hand", at, err),
			}
			return InventoriedUnit{}, &diag, false, nil
		}
		data = upgraded
		identity, _, oar, err := PolicyDocumentIdentity(data)
		if err != nil {
			return InventoriedUnit{}, nil, false, fmt.Errorf("%s: %w", at, err)
		}
		if oar {
			id = PolicyUnitID(identity)
		}
	}
	return InventoriedUnit{
		ID:      id,
		Kind:    kind,
		Path:    at,
		Content: data,
	}, nil, true, nil
}

func validatePackYAMLConsumption(p Pack) error {
	return p.Root.Walk(func(at Source, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", "vendor", "node_modules":
				return filepath.SkipDir
			default:
				return nil
			}
		}
		rel := at.RelTo(p.Root)
		if !isYAMLPath(rel) || packYAMLConsumed(p.ID, rel) {
			return nil
		}
		return fmt.Errorf("%s: YAML has no catalog unit or fixed-path consumer", rel)
	})
}

func isYAMLPath(rel string) bool {
	rel = filepath.ToSlash(strings.TrimSpace(rel))
	return strings.HasSuffix(rel, ".yaml") || strings.HasSuffix(rel, ".yml")
}

func packYAMLConsumed(packID, rel string) bool {
	rel = filepath.ToSlash(strings.TrimSpace(rel))
	if rel == config.PackManifestName || rel == filepath.ToSlash(filepath.Join(AgentsKindRoot, "prompts", config.PersonaContractFile)) {
		return true
	}
	if strings.HasPrefix(filepath.Base(rel), "_") {
		return false
	}
	parts := strings.Split(rel, "/")
	if len(parts) == 2 && parts[0] == "profiles" && strings.HasSuffix(parts[1], ".yaml") {
		return true
	}
	if UnitIDFor(packID, rel) != "" {
		return true
	}
	leaf, stock := strings.CutPrefix(packID, StockPackIDPrefix)
	return stock && !strings.Contains(leaf, "/") && config.ConsumesPackYAML(config.StockPacks.Join(leaf, rel))
}

func validateUniqueUnitIDs(packID string, units []InventoriedUnit) error {
	seen := make(map[string]Source, len(units))
	for _, unit := range units {
		if previous, ok := seen[unit.ID]; ok {
			return fmt.Errorf("pack %s defines unit %s more than once (%s and %s)", packID, unit.ID, previous.String(), unit.Path.String())
		}
		seen[unit.ID] = unit.Path
	}
	return nil
}

// DiagUnitNotRegular identifies non-regular files excluded from publication.
const DiagUnitNotRegular = "unit_not_regular"

// DiagPolicyCandidateRefused identifies an OAR 1.0 candidate rule with no OAR
// 1.0 equivalent; the rest of its pack loads.
const DiagPolicyCandidateRefused = "policy_candidate_refused"

// UnitIDFor maps a pack-relative path to its public unit id.
// Provider-scoped kinds return empty when packID is missing.
func UnitIDFor(packID, rel string) string {
	rel = strings.TrimPrefix(filepath.ToSlash(rel), "/")
	if rel == "" {
		return ""
	}
	parts := strings.Split(rel, "/")
	kindRoot := KindRootForUnitID(rel)
	if ProviderScoped(kindRoot) && strings.TrimSpace(packID) == "" {
		return ""
	}
	spec, ok := kindRootByName[kindRoot]
	if !ok {
		return ""
	}
	return spec.UnitID(packID, rel, parts)
}

// LoadManifest reads extension.yaml from a pack root on disk — an install
// staging dir, a cached pack, or a linked author folder.
func LoadManifest(packRoot string) (Manifest, error) { return ManifestAt(OnDisk(packRoot)) }

// ManifestAt reads extension.yaml from a pack root of either kind.
func ManifestAt(root Source) (Manifest, error) {
	data, err := root.Join(config.PackManifestName).Read()
	if err != nil {
		return Manifest{}, err
	}
	return ParseManifest(root.String(), data)
}

var (
	stockMu         sync.Mutex
	stockContentSet bool
	stockContentGen uint64
	stockContent    []PackContent
	stockContentErr error
)

// DiscoverStockContent inventories every stock pack once per bundled-source generation.
func DiscoverStockContent() ([]PackContent, error) {
	gen := config.SourceGeneration()
	stockMu.Lock()
	defer stockMu.Unlock()
	if !stockContentSet || stockContentGen != gen {
		stockContent, stockContentErr = inventoryStockContent()
		stockContentGen, stockContentSet = gen, true
	}
	if stockContentErr != nil {
		return nil, stockContentErr
	}
	return clonePackContents(stockContent), nil
}

func inventoryStockContent() ([]PackContent, error) {
	packs, err := discoverStockAll()
	if err != nil {
		return nil, err
	}
	out := make([]PackContent, 0, len(packs))
	for _, p := range packs {
		man, err := ManifestAt(p.Root)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.ID, err)
		}
		pc, err := InventoryPack(p, man)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.ID, err)
		}
		out = append(out, pc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Pack.ID < out[j].Pack.ID })
	return out, nil
}

func clonePackContents(in []PackContent) []PackContent {
	out := make([]PackContent, len(in))
	for i, pc := range in {
		out[i] = pc
		out[i].Units = slices.Clone(pc.Units)
		out[i].Diagnostics = slices.Clone(pc.Diagnostics)
	}
	return out
}
