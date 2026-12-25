package invariants

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/wireschema"
	"gopkg.in/yaml.v3"
)

// Vocabulary is one closed set of string identifiers declared by an OpenAPI
// vocabulary file or a bundled host catalog.
type Vocabulary struct {
	Name         string
	Kind         string // "wire-vocab" or "catalog"
	Source       string // repo-relative primary source
	Values       map[string]bool
	Retired      map[string]bool
	GoPackage    string
	GoFile       string
	GoConstants  map[string]string
	ToolSchemas  []string
	Groups       map[string]map[string]bool
	declarations map[string]map[string]bool
}

// DeclaresSequence recognizes only the YAML sequence that supplied the members.
func (v *Vocabulary) DeclaresSequence(file, location string) bool {
	return v.declarations[file][location]
}

// YAMLChild appends a mapping key as one JSON Pointer token.
func YAMLChild(location, key string) string {
	return location + "/" + strings.NewReplacer("~", "~0", "/", "~1").Replace(key)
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
func Vocabularies(c *Corpus) *VocabIndex {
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
	GoUntyped   bool     `yaml:"go_untyped"`
	GoFile      string   `yaml:"go_file"`
	GoPrefix    string   `yaml:"go_const_prefix"`
	ToolSchemas []string `yaml:"tool_schemas"`
	Values      []struct {
		ID      string   `yaml:"id"`
		Go      string   `yaml:"go"`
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
		var constants map[string]string
		if doc.GoUntyped {
			constants = make(map[string]string)
		}
		for _, entry := range doc.Values {
			entry.ID = strings.TrimSpace(entry.ID)
			if entry.ID == "" {
				continue
			}
			if entry.Retired {
				retired[entry.ID] = true
			} else {
				if doc.GoUntyped {
					name, err := wireschema.EnumConstant(doc.Name, doc.GoPrefix, entry.ID, entry.Go)
					if err != nil {
						return nil, fmt.Errorf("%s: %w", rel, err)
					}
					constants[name] = entry.ID
				}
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
		if pkgDir := strings.Trim(doc.GoPackage, "/"); pkgDir != "" {
			goPkg = strings.TrimPrefix(pkgDir, "lycaon/")
		}
		out = append(out, &Vocabulary{
			Name:        doc.Name,
			Kind:        "wire-vocab",
			Source:      rel,
			Values:      vals,
			Retired:     retired,
			GoPackage:   goPkg,
			GoFile:      wireschema.EnumFile(doc.Name, doc.GoFile),
			GoConstants: constants,
			ToolSchemas: doc.ToolSchemas,
			Groups:      groups,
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

// Unclaimed returns the states of a result that waits to land. Whether a result
// waits is asked for all of them at once.
func Unclaimed(r *Run) map[string]bool {
	vocabs := Part(r.Corpus, "wire vocabularies", func() ([]*Vocabulary, error) { return loadWireVocabs(r.Corpus) })
	at := slices.IndexFunc(vocabs, func(v *Vocabulary) bool { return v.Name == "WorkerMergeStatus" })
	if at < 0 || len(vocabs[at].Groups["unclaimed"]) < 2 {
		r.Fatalf("WorkerMergeStatus declares no group of states that wait to land")
	}
	return vocabs[at].Groups["unclaimed"]
}
