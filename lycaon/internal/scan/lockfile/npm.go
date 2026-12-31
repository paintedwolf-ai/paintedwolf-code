package lockfile

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

type npmPackage struct {
	Name                 string
	Version              string
	Link                 bool
	Dependencies         map[string]string
	DevDependencies      map[string]string
	OptionalDependencies map[string]string
	PeerDependencies     map[string]string
}

const npmFolder = "node_modules/"

func npmLocation(folder string) (string, bool) {
	p := "/" + folder
	i := strings.LastIndex(p, "/"+npmFolder)
	if i < 0 {
		return "", false
	}
	return p[i+1+len(npmFolder):], true
}

// readNPM reads the packages map of lockfileVersion 2 and 3. Its keys are
// install folders; a key outside node_modules is a package of the project.
func readNPM(text []byte) (*Graph, error) {
	var lock struct {
		Packages map[string]npmPackage
	}
	if err := json.Unmarshal(text, &lock); err != nil {
		return nil, err
	}
	if lock.Packages == nil {
		return nil, ErrFormat
	}
	g := newGraph()
	for folder, p := range lock.Packages {
		if name, installed := npmLocation(folder); installed && !p.Link {
			g.add(folder, Package{cmp.Or(p.Name, name), p.Version})
		}
	}
	for folder, p := range lock.Packages {
		_, installed := g.nodes[folder]
		if p.Link {
			continue
		}
		groups := []map[string]string{p.Dependencies}
		if !installed {
			groups = append(groups, p.DevDependencies)
		}
		required := len(groups)
		groups = append(groups, p.OptionalDependencies, p.PeerDependencies)
		for i, group := range groups {
			for name := range group {
				// npm leaves out optional and peer packages it did not install.
				to, ok := npmResolve(lock.Packages, folder, name)
				if !ok {
					if _, optional := p.OptionalDependencies[name]; i < required && !optional {
						return nil, unknown(folder, name)
					}
					continue
				}
				if installed {
					g.link(folder, to)
				} else if _, locked := g.nodes[to]; locked {
					g.require(to, name)
				}
			}
		}
	}
	return g, nil
}

// npmResolve looks a name up as Node does, from the folder outwards.
func npmResolve(packages map[string]npmPackage, folder, name string) (string, bool) {
	for {
		if folder != "node_modules" && !strings.HasSuffix(folder, "/node_modules") {
			at := npmFolder + name
			if folder != "" {
				at = folder + "/" + at
			}
			if _, ok := packages[at]; ok {
				return at, true
			}
		}
		if folder == "" {
			return "", false
		}
		folder = folder[:max(strings.LastIndexByte(folder, '/'), 0)]
	}
}

type pnpmRequirement struct{ Version string }

type pnpmLock struct {
	LockfileVersion string `yaml:"lockfileVersion"`
	Importers       map[string]struct {
		Dependencies         map[string]pnpmRequirement
		DevDependencies      map[string]pnpmRequirement `yaml:"devDependencies"`
		OptionalDependencies map[string]pnpmRequirement `yaml:"optionalDependencies"`
	}
	// Packages names what the key leaves out, as for a package from a URL.
	Packages  map[string]Package
	Snapshots map[string]struct {
		Dependencies         map[string]string
		OptionalDependencies map[string]string `yaml:"optionalDependencies"`
	}
}

// readPNPM reads lockfileVersion 9. The file can hold a second document for
// pnpm's own packages.
func readPNPM(text []byte) (*Graph, error) {
	g := newGraph()
	decoder := yaml.NewDecoder(strings.NewReader(string(text)))
	for documents := 0; ; documents++ {
		var lock pnpmLock
		if err := decoder.Decode(&lock); err != nil {
			if documents > 0 && errors.Is(err, io.EOF) {
				return g, nil
			}
			return nil, err
		}
		if !strings.HasPrefix(lock.LockfileVersion, "9.") {
			return nil, ErrFormat
		}
		if err := g.addPNPM(lock, documents); err != nil {
			return nil, err
		}
	}
}

func (g *Graph) addPNPM(lock pnpmLock, document int) error {
	prefix := strconv.Itoa(document) + ":"
	for id := range lock.Snapshots {
		p, ok := pnpmPackage(id)
		if !ok {
			return fmt.Errorf("%w: package %q", ErrFormat, id)
		}
		key, _, _ := strings.Cut(id, "(")
		stated := lock.Packages[key]
		g.add(prefix+id, Package{cmp.Or(stated.Name, p.Name), cmp.Or(stated.Version, p.Version)})
	}
	// A value is a version, or the whole package for one under another name.
	// pnpm locks every package but those of the project's own workspace, whose
	// requirements are listed under importers.
	resolve := func(name, value string) (string, bool) {
		id := name + "@" + value
		if _, ok := lock.Snapshots[id]; ok {
			return prefix + id, true
		}
		_, ok := lock.Snapshots[value]
		return prefix + value, ok
	}
	for path, importer := range lock.Importers {
		for i, group := range []map[string]pnpmRequirement{importer.Dependencies, importer.DevDependencies, importer.OptionalDependencies} {
			for name, r := range group {
				if id, ok := resolve(name, r.Version); ok {
					g.require(id, name)
				} else if i < 2 && !strings.HasPrefix(r.Version, "link:") {
					return unknown(path, name)
				}
			}
		}
	}
	for from, s := range lock.Snapshots {
		for i, group := range []map[string]string{s.Dependencies, s.OptionalDependencies} {
			for name, value := range group {
				if to, ok := resolve(name, value); ok {
					g.link(prefix+from, to)
				} else if i == 0 && !strings.HasPrefix(value, "link:") {
					return unknown(from, name)
				}
			}
		}
	}
	return nil
}

// pnpmPackage reads name@version, without the peers in parentheses after it.
func pnpmPackage(id string) (Package, bool) {
	plain, _, _ := strings.Cut(id, "(")
	k := strings.LastIndex(plain, "@")
	if k <= 0 {
		return Package{}, false
	}
	// A version that is a URL can hold an @ of its own.
	if scope := strings.Index(plain[1:], "@"); scope >= 0 {
		k = scope + 1
	}
	return Package{plain[:k], plain[k+1:]}, true
}
