package oar

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
)

// Finding is a detector observation evaluated by a rule condition.
type Finding struct {
	Fact  string  // catalogue fact name
	Value any     // structured detector output
	Score float64 // numeric detector score
}

// Detector is the content-safety fact-provider seam.
// Name is the short id; registry keys are detector://<name>.
type Detector interface {
	Name() string
	Inspect(gc *GuardContext) ([]Finding, error)
}

// DetectorURI builds or normalizes a detector:// ref.
func DetectorURI(nameOrRef string) string {
	s := strings.TrimSpace(nameOrRef)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "detector://") {
		return s
	}
	return "detector://" + s
}

// DetectorRegistry maps detector:// refs to implementations.
type DetectorRegistry struct {
	byRef map[string]Detector
}

// NewDetectorRegistry returns an empty registry.
func NewDetectorRegistry() *DetectorRegistry {
	return &DetectorRegistry{byRef: map[string]Detector{}}
}

// Register adds a detector under detector://<Name()>.
func (r *DetectorRegistry) Register(d Detector) {
	if r == nil || d == nil {
		return
	}
	if r.byRef == nil {
		r.byRef = map[string]Detector{}
	}
	r.byRef[DetectorURI(d.Name())] = d
}

// Lookup returns a detector by ref or short name, or nil.
func (r *DetectorRegistry) Lookup(ref string) Detector {
	if r == nil || r.byRef == nil {
		return nil
	}
	return r.byRef[DetectorURI(ref)]
}

// Dispatch runs a detector for a kind:detector rule. Its error reaches the
// rule's on_error in the pipeline.
func (r *DetectorRegistry) Dispatch(ref string, gc *GuardContext) ([]Finding, error) {
	if r == nil {
		return nil, fmt.Errorf("detector registry unset")
	}
	uri := DetectorURI(ref)
	if uri == "" {
		return nil, fmt.Errorf("detector ref required")
	}
	d := r.Lookup(uri)
	if d == nil {
		return nil, fmt.Errorf("detector %q not registered", uri)
	}
	return d.Inspect(gc)
}

// isDetectorFact reports whether a detector may publish name: the facts of
// the content-safety profile, which the OAR vocabulary defines as registered
// detectors' observations.
func isDetectorFact(name string) bool {
	return declaredFactProfiles[name] == oarcopy.ProfileContentSafety
}

// detectorFactNames lists the detector facts in declaration order.
var detectorFactNames = buildDetectorFactNames()

func buildDetectorFactNames() []string {
	var out []string
	for _, d := range factDecls {
		if name := publishedName(d.name, d.tier); isDetectorFact(name) {
			out = append(out, name)
		}
	}
	return out
}

// ApplyFindings publishes detector observations on gc. A finding for a fact
// outside the detector facts is refused. A double fact without a structured
// value takes the finding's score; a list fact holding one value becomes a
// one-element list.
func ApplyFindings(gc *GuardContext, findings []Finding) error {
	if gc == nil {
		return nil
	}
	for _, f := range findings {
		if !isDetectorFact(f.Fact) {
			return fmt.Errorf("[OAR-OPS-10] detector finding names %q, which is not a detector fact", f.Fact)
		}
	}
	if gc.Published == nil {
		gc.Published = map[string]any{}
	}
	for _, f := range findings {
		value := f.Value
		switch oarcore.FactType(declaredFactTypes[f.Fact]) {
		case oarcore.TypeBool, oarcore.TypeInt, oarcore.TypeString, oarcore.TypeListString, oarcore.TypeMap:
			// The detector already supplies the declared representation.
		case oarcore.TypeDouble:
			if value == nil {
				value = f.Score
			}
		case oarcore.TypeListMap:
			if _, isList := value.([]any); !isList && value != nil {
				value = []any{value}
			}
		}
		gc.Published[f.Fact] = value
	}
	return nil
}

// detectorFactState is the detector facts published before a detector rule
// ran, restored when the rule raises.
type detectorFactState map[string]detectorPublishedFact

type detectorPublishedFact struct {
	value   any
	present bool
}

func captureDetectorFacts(gc *GuardContext) detectorFactState {
	if gc == nil {
		return nil
	}
	state := make(detectorFactState, len(detectorFactNames))
	for _, name := range detectorFactNames {
		value, present := gc.Published[name]
		state[name] = detectorPublishedFact{value: value, present: present}
	}
	return state
}

func restoreDetectorFacts(gc *GuardContext, state detectorFactState) {
	if gc == nil {
		return
	}
	for _, name := range detectorFactNames {
		prior := state[name]
		if prior.present {
			if gc.Published == nil {
				gc.Published = map[string]any{}
			}
			gc.Published[name] = prior.value
		} else {
			delete(gc.Published, name)
		}
	}
}
