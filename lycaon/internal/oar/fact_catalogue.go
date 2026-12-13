package oar

// Fact classes group facts by where their values come from.
const (
	FactClassStructural    = "structural"
	FactClassEngineCounter = "engine_counter"
	FactClassDetector      = "detector"
)

// FactInfo is the docs-facing projection of one catalogue fact.
type FactInfo struct {
	Name          string
	Type          string
	Class         string
	Tier          FactTier
	Profile       string // standard profile name; empty unless Tier is standard
	PublishedName string // qualified host fact name; empty for portable facts
}

// FunctionInfo is the docs-facing projection of one observation function.
type FunctionInfo struct {
	Name          string
	Signature     string
	Tier          FactTier
	Profile       string
	PublishedName string
}

// FactCatalogue returns the catalogue facts in declaration order.
func FactCatalogue() []FactInfo {
	counters := counterActivation(NewGuardContext())
	out := make([]FactInfo, 0, len(factDecls))
	for _, d := range factDecls {
		class := FactClassStructural
		if _, ok := counters[d.name]; ok {
			class = FactClassEngineCounter
		} else if isDetectorFact(d.name) {
			class = FactClassDetector
		}
		out = append(out, FactInfo{
			Name:          d.name,
			Type:          factTypeString(d.typ),
			Class:         class,
			Tier:          d.tier,
			Profile:       d.profile,
			PublishedName: hostPublishedName(d.name, d.tier),
		})
	}
	return out
}

// ObservationFunctionCatalogue returns the parameterized observation functions
// in declaration order.
func ObservationFunctionCatalogue() []FunctionInfo {
	out := make([]FunctionInfo, 0, len(observationFns))
	for _, f := range observationFns {
		out = append(out, FunctionInfo{
			Name:          f.name,
			Signature:     "(string) -> " + factTypeString(f.ret),
			Tier:          f.tier,
			Profile:       f.profile,
			PublishedName: hostPublishedName(f.name, f.tier),
		})
	}
	return out
}

// OccurrenceFactCatalogue returns the occurrence facts in declaration order.
func OccurrenceFactCatalogue() []FactInfo {
	out := make([]FactInfo, 0, len(occurrenceFactDecls))
	for _, d := range occurrenceFactDecls {
		out = append(out, FactInfo{
			Name:          d.name,
			Type:          factTypeString(d.typ),
			Class:         FactClassStructural,
			Tier:          d.tier,
			Profile:       d.profile,
			PublishedName: hostPublishedName(d.name, d.tier),
		})
	}
	return out
}

func hostPublishedName(name string, tier FactTier) string {
	if tier != FactTierHost {
		return ""
	}
	return publishedName(name, tier)
}
