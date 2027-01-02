package lockfile

import (
	"maps"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// A dependency may omit its version or source only if the other fields
// identify one package. Each entry keeps its own edges, even for equal versions.
type tomlPackage struct {
	Name, Version string
	Source        map[string]string
}

type tomlGraph struct {
	graph  *Graph
	byName map[string][]string
	source map[string]map[string]string
}

func newTOMLGraph() *tomlGraph {
	return &tomlGraph{newGraph(), map[string][]string{}, map[string]map[string]string{}}
}

func (g *tomlGraph) register(i int, p tomlPackage) {
	id := strconv.Itoa(i)
	g.graph.add(id, Package{p.Name, p.Version})
	g.byName[p.Name] = append(g.byName[p.Name], id)
	g.source[id] = p.Source
}

func (g *tomlGraph) connect(i int, own bool, dep tomlPackage) error {
	from := strconv.Itoa(i)
	var to string
	for _, id := range g.byName[dep.Name] {
		if dep.Version != "" && dep.Version != g.graph.nodes[id].Version {
			continue
		}
		if len(dep.Source) != 0 && !maps.Equal(g.source[id], dep.Source) {
			continue
		}
		if to != "" {
			return ErrFormat
		}
		to = id
	}
	if to == "" {
		return unknown(g.graph.nodes[from].Name, dep.Name)
	}
	if own {
		g.graph.require(to, dep.Name)
	} else {
		g.graph.link(from, to)
	}
	return nil
}

func cargoDependency(d string) (tomlPackage, error) {
	plain, source, qualified := strings.Cut(d, " (")
	fields := strings.Fields(plain)
	if len(fields) < 1 || len(fields) > 2 {
		return tomlPackage{}, ErrFormat
	}
	dep := tomlPackage{Name: fields[0]}
	if len(fields) == 2 {
		dep.Version = fields[1]
	}
	if qualified {
		value, ok := strings.CutSuffix(source, ")")
		if !ok || value == "" {
			return tomlPackage{}, ErrFormat
		}
		dep.Source = map[string]string{"source": value}
	}
	return dep, nil
}

func readCargo(text []byte) (*Graph, error) {
	var lock struct {
		Package []struct {
			Name, Version, Source string
			Dependencies          []string
		}
	}
	if err := toml.Unmarshal(text, &lock); err != nil {
		return nil, err
	}
	g := newTOMLGraph()
	for i, p := range lock.Package {
		g.register(i, tomlPackage{p.Name, p.Version, map[string]string{"source": p.Source}})
	}
	for i, p := range lock.Package {
		for _, d := range p.Dependencies {
			dep, err := cargoDependency(d)
			if err != nil {
				return nil, err
			}
			if err := g.connect(i, p.Source == "", dep); err != nil {
				return nil, err
			}
		}
	}
	return g.graph, nil
}

func readUV(text []byte) (*Graph, error) {
	var lock struct {
		Package []struct {
			Name, Version string
			Source        map[string]string
			Dependencies  []tomlPackage
			Optional      map[string][]tomlPackage `toml:"optional-dependencies"`
			Dev           map[string][]tomlPackage `toml:"dev-dependencies"`
		}
	}
	if err := toml.Unmarshal(text, &lock); err != nil {
		return nil, err
	}
	g := newTOMLGraph()
	for i, p := range lock.Package {
		g.register(i, tomlPackage{p.Name, p.Version, p.Source})
	}
	for i, p := range lock.Package {
		own := p.Source["editable"] != "" || p.Source["virtual"] != "" || p.Source["directory"] != ""
		all := p.Dependencies
		for _, groups := range []map[string][]tomlPackage{p.Optional, p.Dev} {
			for _, group := range groups {
				all = append(all, group...)
			}
		}
		for _, d := range all {
			if err := g.connect(i, own, d); err != nil {
				return nil, err
			}
		}
	}
	return g.graph, nil
}
