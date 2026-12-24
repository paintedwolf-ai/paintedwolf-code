package lockfile

import (
	"strings"

	"github.com/pelletier/go-toml/v2"
)

type tomlPackage struct {
	Name    string
	Version string
}

// tomlGraph adds the locked packages and returns how a dependency is found:
// by name, and by version where the file locks several.
func tomlGraph(packages []tomlPackage) (*Graph, func(name, version string) []string) {
	g := newGraph()
	byName := map[string][]string{}
	for _, p := range packages {
		id := p.Name + " " + p.Version
		g.add(id, Package(p))
		byName[p.Name] = append(byName[p.Name], id)
	}
	return g, func(name, version string) []string {
		if version == "" {
			return byName[name]
		}
		if id := name + " " + version; g.nodes[id] != (Package{}) {
			return []string{id}
		}
		return nil
	}
}

// readCargo reads versions 1 to 4. A package without a source is a crate of
// the project.
func readCargo(text []byte) (*Graph, error) {
	var lock struct {
		Package []struct {
			Name         string
			Version      string
			Source       string
			Dependencies []string
		}
	}
	if err := toml.Unmarshal(text, &lock); err != nil {
		return nil, err
	}
	var packages []tomlPackage
	for _, p := range lock.Package {
		packages = append(packages, tomlPackage{p.Name, p.Version})
	}
	g, find := tomlGraph(packages)
	for _, p := range lock.Package {
		for _, d := range p.Dependencies {
			// "name", "name version" or "name version (source)".
			parts := strings.Fields(d)
			version := ""
			if len(parts) > 1 {
				version = parts[1]
			}
			if err := g.connect(tomlPackage{p.Name, p.Version}, p.Source == "", d, find(parts[0], version)); err != nil {
				return nil, err
			}
		}
	}
	return g, nil
}

// uvLocal are the sources uv writes for a package of the project.
var uvLocal = []string{"editable", "virtual", "directory"}

type uvDependency struct{ Name, Version string }

func readUV(text []byte) (*Graph, error) {
	var lock struct {
		Package []struct {
			Name         string
			Version      string
			Source       map[string]any
			Dependencies []uvDependency
			Optional     map[string][]uvDependency `toml:"optional-dependencies"`
			Dev          map[string][]uvDependency `toml:"dev-dependencies"`
		}
	}
	if err := toml.Unmarshal(text, &lock); err != nil {
		return nil, err
	}
	var packages []tomlPackage
	for _, p := range lock.Package {
		packages = append(packages, tomlPackage{p.Name, p.Version})
	}
	g, find := tomlGraph(packages)
	for _, p := range lock.Package {
		own := false
		for _, source := range uvLocal {
			_, found := p.Source[source]
			own = own || found
		}
		all := p.Dependencies
		for _, groups := range []map[string][]uvDependency{p.Optional, p.Dev} {
			for _, group := range groups {
				all = append(all, group...)
			}
		}
		for _, d := range all {
			if err := g.connect(tomlPackage{p.Name, p.Version}, own, d.Name, find(d.Name, d.Version)); err != nil {
				return nil, err
			}
		}
	}
	return g, nil
}

// connect records what one package requires. The project's own packages can
// require each other; what they require is direct either way.
func (g *Graph) connect(from tomlPackage, own bool, name string, to []string) error {
	if len(to) == 0 {
		return unknown(from.Name, name)
	}
	for _, id := range to {
		if own {
			g.direct[id] = true
		} else {
			g.link(from.Name+" "+from.Version, id)
		}
	}
	return nil
}
