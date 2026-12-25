package oar

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
)

// FactTier classifies a fact for portability.
type FactTier string

const (
	FactTierCore     FactTier = "core"     // every conforming host provides these
	FactTierStandard FactTier = "standard" // hosts implementing a named profile
	FactTierHost     FactTier = "host"     // published under the host namespace
)

// factDecl is one typed fact in the closed environment.
type factDecl struct {
	name    string
	typ     oarcore.FactType
	tier    FactTier
	profile string // standard profile name; empty unless tier is standard
}

// factDecls is the closed fact environment of the bundled engine declaration
// (config/packs/painted-wolf/platform/host/anchors/oar-profile.yaml): core
// facts, the facts of every standard profile it claims, then its host_facts in
// declaration order. The OAR vocabulary (oarcore) defines the core and profile
// facts and the declaration defines the host facts; nothing restates them here.
var factDecls = buildFactDecls(bundledEnvironment())

// observationFn is one parameterized observation function: its declaration
// from the environment and the host binding that evaluates it.
type observationFn struct {
	name    string
	ret     oarcore.FactType
	tier    FactTier
	profile string // standard profile name; empty unless tier is standard
	bind    func(h *evalHolder, s string) (any, error)
}

// observationBindings evaluates each declared observation function by its bare
// name. The environment declares the signature; a declared function without a
// binding, or a binding without a declaration, fails at package load.
var observationBindings = map[string]func(h *evalHolder, s string) (any, error){
	// Another rule's counters, named by id in the reading rule's namespace
	// ([OAR-FIRE-6]).
	"fire_count_of": func(h *evalHolder, s string) (any, error) {
		return h.counterOf(s, CounterFire), nil
	},
	"breaker_count_of": func(h *evalHolder, s string) (any, error) {
		return h.counterOf(s, CounterBreaker), nil
	},
	// Typed accessors expose heterogeneous tool arguments.
	"tool_arg_string": func(h *evalHolder, s string) (any, error) {
		return EvalToolArgString(h.get(), s), nil
	},
	"tool_arg_int": func(h *evalHolder, s string) (any, error) {
		return EvalToolArgInt(h.get(), s), nil
	},
	"tool_arg_bool": func(h *evalHolder, s string) (any, error) {
		return EvalToolArgBool(h.get(), s), nil
	},
	// The members of mcp_result that selection cannot type.
	"mcp_field_bool": func(h *evalHolder, s string) (any, error) {
		return mcpMember[bool](h.get(), s)
	},
	"mcp_field_int": func(h *evalHolder, s string) (any, error) {
		return mcpMember[int64](h.get(), s)
	},
}

var observationFns = buildObservationFns(bundledEnvironment())

var bundledEnv struct {
	once sync.Once
	env  *oarcore.Environment
	decl *EngineDeclaration
}

// bundledEnvironment is the environment of the stock engine declaration. The
// declaration ships embedded, so a failure here is a build defect.
func bundledEnvironment() *oarcore.Environment {
	bundledEnv.once.Do(func() {
		raw, err := config.ReadEmbedded(config.OARProfile)
		if err != nil {
			panic(fmt.Sprintf("oar: read bundled engine declaration: %v", err))
		}
		decl, err := ParseEngineDeclarationShape(raw)
		if err != nil {
			panic(fmt.Sprintf("oar: bundled engine declaration: %v", err))
		}
		env, err := decl.Environment()
		if err != nil {
			panic(fmt.Sprintf("oar: bundled engine declaration: %v", err))
		}
		bundledEnv.env, bundledEnv.decl = env, decl
	})
	return bundledEnv.env
}

func factTierOf(t oarcore.Tier) FactTier {
	switch t {
	case oarcore.TierCore:
		return FactTierCore
	case oarcore.TierStandard:
		return FactTierStandard
	case oarcore.TierHost:
		return FactTierHost
	}
	return FactTierHost
}

func buildFactDecls(env *oarcore.Environment) []factDecl {
	var portable []factDecl
	for name, decl := range env.Facts {
		if decl.Tier != oarcore.TierHost {
			portable = append(portable, factDecl{name, decl.Type, factTierOf(decl.Tier), decl.Profile})
		}
	}
	sort.Slice(portable, func(i, j int) bool {
		a, b := portable[i], portable[j]
		if a.tier != b.tier {
			return a.tier == FactTierCore
		}
		if a.profile != b.profile {
			return a.profile < b.profile
		}
		return a.name < b.name
	})
	out := portable
	for _, declared := range bundledEnv.decl.HostFacts {
		if decl, ok := env.Facts[declared.Name]; ok {
			out = append(out, factDecl{BareFactName(declared.Name), decl.Type, FactTierHost, ""})
		}
	}
	return out
}

func buildObservationFns(env *oarcore.Environment) []observationFn {
	profileOf := map[string]string{}
	for profile, def := range oarcore.StandardProfiles() {
		for name := range def.Functions {
			profileOf[name] = profile
		}
	}
	names := make([]string, 0, len(env.Functions))
	for name := range env.Functions {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]observationFn, 0, len(names))
	bound := map[string]bool{}
	for _, published := range names {
		decl := env.Functions[published]
		name := BareFactName(published)
		bind, ok := observationBindings[name]
		if !ok {
			panic(fmt.Sprintf("oar: declared observation function %s has no host binding", published))
		}
		bound[name] = true
		out = append(out, observationFn{name, decl.Sig.Ret, factTierOf(decl.Tier), profileOf[published], bind})
	}
	for name := range observationBindings {
		if !bound[name] {
			panic(fmt.Sprintf("oar: observation binding %s is not declared", name))
		}
	}
	return out
}

func factTypeString(t oarcore.FactType) string { return string(t) }

func buildFactTiers() map[string]FactTier {
	out := make(map[string]FactTier, len(factDecls)+len(observationFns))
	for _, d := range factDecls {
		out[d.name] = d.tier
	}
	for _, f := range observationFns {
		out[f.name] = f.tier
	}
	return out
}

// BareFactName strips the host namespace prefix when present.
func BareFactName(published string) string {
	return strings.TrimPrefix(published, oarcopy.HostFactNamespace+".")
}

var standardProfileFacts = oarcopy.StandardProfileFacts()

// StandardProfiles returns the profile names in stable order.
func StandardProfiles() []string {
	out := make([]string, 0, len(standardProfileFacts))
	for name := range standardProfileFacts {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}
