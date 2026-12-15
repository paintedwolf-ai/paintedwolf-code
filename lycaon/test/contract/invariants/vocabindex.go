package invariants

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Vocabulary is one closed set of string identifiers declared by an OpenAPI
// vocabulary file or a bundled host catalog.
type Vocabulary struct {
	Name        string
	Kind        string // "wire-vocab" or "catalog"
	Source      string // repo-relative path of the source file or directory
	Values      map[string]bool
	Retired     map[string]bool
	GoPackage   string
	ToolSchemas []string
	Groups      map[string]map[string]bool
	// LoaderPrefixes lists repo-relative path prefixes that define, generate,
	// or load this vocabulary and are therefore authoritative rather than copies.
	LoaderPrefixes []string
}

// IsAuthoritative reports whether rel (repo-relative slash path) is a declared
// source, generated reader, or loader for this vocabulary.
func (v *Vocabulary) IsAuthoritative(rel string) bool {
	rel = cleanRel(rel)
	if rel == v.Source || strings.HasPrefix(rel, v.Source+"/") {
		return true
	}
	for _, prefix := range v.LoaderPrefixes {
		p := cleanRel(prefix)
		if rel == p || strings.HasPrefix(rel, p+"/") {
			return true
		}
	}
	return false
}

// ContainsAll reports whether every member is a declared value of v.
func (v *Vocabulary) ContainsAll(members []string) bool {
	if len(members) == 0 {
		return false
	}
	for _, m := range members {
		if !v.Values[m] && !v.Retired[m] {
			return false
		}
	}
	return true
}

// VocabIndex holds every declared wire vocabulary and host catalog indexed
// once per Corpus.
type VocabIndex struct {
	list   []*Vocabulary
	byName map[string]*Vocabulary
}

// Vocabularies returns the indexed declared vocabularies and host catalogs.
func (c *Corpus) Vocabularies() *VocabIndex {
	return Part(c, "declared vocabularies", func() (*VocabIndex, error) {
		return loadVocabIndex(c)
	})
}

// All returns every declared vocabulary sorted by name.
func (idx *VocabIndex) All() []*Vocabulary {
	return idx.list
}

// ByName returns the named vocabulary, if present.
func (idx *VocabIndex) ByName(name string) (*Vocabulary, bool) {
	v, ok := idx.byName[name]
	return v, ok
}

// Matching returns every declared vocabulary whose member set contains all of
// members, sorted by name.
func (idx *VocabIndex) Matching(members []string) []*Vocabulary {
	var out []*Vocabulary
	for _, v := range idx.list {
		if v.ContainsAll(members) {
			out = append(out, v)
		}
	}
	return out
}

func loadVocabIndex(c *Corpus) (*VocabIndex, error) {
	var vocabs []*Vocabulary

	wireVocabs, err := loadWireVocabs(c)
	if err != nil {
		return nil, err
	}
	vocabs = append(vocabs, wireVocabs...)

	catalogVocabs, err := loadCatalogVocabs(c)
	if err != nil {
		return nil, err
	}
	vocabs = append(vocabs, catalogVocabs...)

	sort.Slice(vocabs, func(i, j int) bool { return vocabs[i].Name < vocabs[j].Name })
	byName := make(map[string]*Vocabulary, len(vocabs))
	for _, v := range vocabs {
		if _, dup := byName[v.Name]; dup {
			return nil, fmt.Errorf("duplicate declared vocabulary %q", v.Name)
		}
		byName[v.Name] = v
	}
	return &VocabIndex{list: vocabs, byName: byName}, nil
}

type wireVocabFile struct {
	Name        string   `yaml:"name"`
	GoPackage   string   `yaml:"go_package"`
	ToolSchemas []string `yaml:"tool_schemas"`
	Values      []struct {
		ID      string   `yaml:"id"`
		Retired bool     `yaml:"retired"`
		Groups  []string `yaml:"groups"`
	} `yaml:"values"`
}

func loadWireVocabs(c *Corpus) ([]*Vocabulary, error) {
	files := c.Tree("docs/openapi/vocab", ".yaml", ".yml")
	out := make([]*Vocabulary, 0, len(files))
	for _, f := range files {
		rel := "docs/openapi/vocab/" + f.Rel
		var doc wireVocabFile
		if err := yaml.Unmarshal(f.Bytes(), &doc); err != nil {
			return nil, fmt.Errorf("parse %s: %w", rel, err)
		}
		if doc.Name == "" || len(doc.Values) == 0 {
			continue
		}
		vals := make(map[string]bool, len(doc.Values))
		retired := map[string]bool{}
		groups := map[string]map[string]bool{}
		for _, entry := range doc.Values {
			if entry.ID == "" {
				continue
			}
			if entry.Retired {
				retired[entry.ID] = true
			} else {
				vals[entry.ID] = true
				for _, name := range entry.Groups {
					if groups[name] == nil {
						groups[name] = map[string]bool{}
					}
					groups[name][entry.ID] = true
				}
			}
		}
		if len(vals)+len(retired) < 2 {
			continue
		}
		goPkg := "pkg/api"
		loaders := []string{
			"docs/openapi",
			"lycaon/cmd/codegen-wire-enums",
			"lycaon/pkg/api",
			"lycaon-den/src/api/types.ts",
		}
		if pkgDir := strings.Trim(doc.GoPackage, "/"); pkgDir != "" {
			goPkg = strings.TrimPrefix(pkgDir, "lycaon/")
			loaders = append(loaders, pkgDir)
		}
		out = append(out, &Vocabulary{
			Name:           doc.Name,
			Kind:           "wire-vocab",
			Source:         rel,
			Values:         vals,
			Retired:        retired,
			GoPackage:      goPkg,
			ToolSchemas:    doc.ToolSchemas,
			Groups:         groups,
			LoaderPrefixes: loaders,
		})
	}
	return out, nil
}

// SortedMembers returns the deduplicated, sorted string members of a literal set.
func SortedMembers(raw []string) []string {
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, s := range raw {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}
