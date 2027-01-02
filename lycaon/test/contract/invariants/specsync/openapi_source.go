package specsync

import (
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"

	"github.com/paintedwolf-ai/snib"
	"gopkg.in/yaml.v3"
)

const openAPISourceRoot = "root.yaml"

// openAPINonFragmentFiles are files under docs/openapi outside the $ref graph.
var openAPINonFragmentFiles = map[string]struct{}{
	"baseline-bundle.yaml": {},
}

// Direct children of these sections are referenceable definitions.
var openAPIDefinitionSections = [][]string{
	{"paths"},
	{"components", "schemas"},
	{"components", "parameters"},
	{"components", "responses"},
	{"components", "requestBodies"},
	{"components", "headers"},
	{"components", "securitySchemes"},
}

type openAPISourceRef struct {
	File    string // Slash path relative to docs/openapi.
	Pointer string // JSON pointer within the file.
}

func (r openAPISourceRef) String() string { return r.File + "#" + r.Pointer }

type openAPISourceTree struct {
	docs        map[string]*yaml.Node
	definitions []openAPISourceRef
}

// sourceTree is the docs/openapi fragment tree, parsed once per corpus.
func sourceTree(r *invariants.Run) openAPISourceTree {
	return invariants.FamilyPart(r.Corpus, "openapi sources", func() (openAPISourceTree, error) {
		return loadOpenAPISourceTree(r)
	})
}

func loadOpenAPISourceTree(r *invariants.Run) (openAPISourceTree, error) {
	tree := openAPISourceTree{docs: make(map[string]*yaml.Node)}
	for _, f := range r.Tree("docs/openapi", ".yaml") {
		rel := filepath.ToSlash(f.Rel)
		if _, skip := openAPINonFragmentFiles[rel]; skip || strings.HasPrefix(rel, "vocab/") {
			continue // Vocabulary reaches the bundle through generated fragments.
		}
		var doc yaml.Node
		if err := yaml.Unmarshal(f.Bytes(), &doc); err != nil {
			return tree, fmt.Errorf("parse %s: %w", rel, err)
		}
		if len(doc.Content) != 1 {
			return tree, fmt.Errorf("empty fragment %s", rel)
		}
		var checked any
		if err := doc.Decode(&checked); err != nil {
			return tree, fmt.Errorf("decode %s: %w", rel, err)
		}
		tree.docs[rel] = doc.Content[0]
	}
	if _, ok := tree.docs[openAPISourceRoot]; !ok {
		return tree, fmt.Errorf("docs/openapi/%s missing", openAPISourceRoot)
	}
	for file, doc := range tree.docs {
		if file == openAPISourceRoot {
			continue // The entrypoint is always reachable.
		}
		for _, section := range openAPIDefinitionSections {
			node, ok := openAPINodeAt(doc, section)
			if !ok {
				continue
			}
			if node.Kind != yaml.MappingNode {
				continue
			}
			for i := 0; i < len(node.Content); i += 2 {
				name := node.Content[i].Value
				tree.definitions = append(tree.definitions, openAPISourceRef{
					File:    file,
					Pointer: "/" + strings.Join(append(append([]string{}, section...), openAPIEscapeToken(name)), "/"),
				})
			}
		}
	}
	sort.Slice(tree.definitions, func(i, j int) bool {
		return tree.definitions[i].String() < tree.definitions[j].String()
	})
	return tree, nil
}

type fragmentProblem struct {
	site    snib.InputSite
	message string
}

func (tree openAPISourceTree) reachable() (map[string][]string, []fragmentProblem) {
	reached := make(map[string][]string)
	seen := make(map[openAPISourceRef]bool)
	var problems []fragmentProblem
	queue := []openAPISourceRef{{File: openAPISourceRoot}}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if seen[cur] {
			continue
		}
		seen[cur] = true
		node, _ := openAPINodeAt(tree.docs[cur.File], openAPIPointerTokens(cur.Pointer))
		reached[cur.File] = append(reached[cur.File], cur.Pointer)
		for _, ref := range openAPICollectRefs(node) {
			site := snib.InputSite{File: "docs/openapi/" + cur.File, Line: ref.Line, Key: "$ref:" + ref.Value}
			target, ok := resolveOpenAPIRef(cur.File, ref.Value)
			switch {
			case !ok:
				problems = append(problems, fragmentProblem{site, fmt.Sprintf("unparsable $ref %q", ref.Value)})
			case tree.docs[target.File] == nil:
				problems = append(problems, fragmentProblem{site, target.String() + " (no such fragment file)"})
			default:
				if _, ok := openAPINodeAt(tree.docs[target.File], openAPIPointerTokens(target.Pointer)); !ok {
					problems = append(problems, fragmentProblem{site, target.String() + " (pointer not found)"})
					continue
				}
				queue = append(queue, target)
			}
		}
	}
	return reached, problems
}

// Referencing a parent pointer also includes its descendant definitions.
func openAPIDefinitionLive(reached map[string][]string, def openAPISourceRef) bool {
	for _, pointer := range reached[def.File] {
		if pointer == "" || pointer == def.Pointer || strings.HasPrefix(def.Pointer, pointer+"/") {
			return true
		}
	}
	return false
}

func resolveOpenAPIRef(fromFile, raw string) (openAPISourceRef, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.Contains(raw, "://") {
		return openAPISourceRef{}, false
	}
	filePart, pointer, _ := strings.Cut(raw, "#")
	if filePart == "" {
		return openAPISourceRef{File: fromFile, Pointer: pointer}, true
	}
	return openAPISourceRef{
		File:    path.Clean(path.Join(path.Dir(fromFile), filePart)),
		Pointer: pointer,
	}, true
}

func openAPICollectRefs(node *yaml.Node) []*yaml.Node {
	var out []*yaml.Node
	switch node.Kind {
	case yaml.MappingNode:
		for i := 0; i < len(node.Content); i += 2 {
			value := node.Content[i+1]
			if node.Content[i].Value == "$ref" {
				out = append(out, value)
			} else {
				out = append(out, openAPICollectRefs(value)...)
			}
		}
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, item := range node.Content {
			out = append(out, openAPICollectRefs(item)...)
		}
	case yaml.ScalarNode:
		return nil
	case yaml.AliasNode:
		return openAPICollectRefs(node.Alias)
	}
	return out
}

func openAPINodeAt(node *yaml.Node, tokens []string) (*yaml.Node, bool) {
	for _, token := range tokens {
		if node.Kind != yaml.MappingNode {
			return nil, false
		}
		var child *yaml.Node
		for i := 0; i < len(node.Content); i += 2 {
			if node.Content[i].Value == token {
				child = node.Content[i+1]
				break
			}
		}
		if child == nil {
			return nil, false
		}
		node = child
	}
	return node, true
}

func openAPIPointerTokens(pointer string) []string {
	pointer = strings.TrimPrefix(pointer, "/")
	if pointer == "" {
		return nil
	}
	parts := strings.Split(pointer, "/")
	for i, part := range parts {
		parts[i] = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
	}
	return parts
}

func openAPIEscapeToken(token string) string {
	return strings.ReplaceAll(strings.ReplaceAll(token, "~", "~0"), "/", "~1")
}

// A definition root.yaml does not reach is invisible to every check of the
// bundled document: reference it or delete it.
func openAPISourceNoOrphanDefinitions(r *invariants.Run) {
	tree := sourceTree(r)
	reached, _ := tree.reachable()
	for _, def := range tree.definitions {
		if !openAPIDefinitionLive(reached, def) {
			node, _ := openAPINodeAt(tree.docs[def.File], openAPIPointerTokens(def.Pointer))
			r.ReportInput(snib.InputSite{File: "docs/openapi/" + def.File, Line: node.Line, Key: def.Pointer}, invariants.ID{Call: "check", Finding: "violation", Key: def.Pointer}, "docs/openapi/%s is unreachable from root.yaml", def)
		}
	}
}

func openAPISourceRefsResolve(r *invariants.Run) {
	_, dangling := sourceTree(r).reachable()
	for _, ref := range dangling {
		r.ReportInput(ref.site, invariants.ID{Call: "check", Finding: "violation", Key: ref.site.Key}, "docs/openapi $ref resolves to nothing: %s", ref.message)
	}
}

func openAPISourceFragmentsAllLive(r *invariants.Run) {
	tree := sourceTree(r)
	reached, _ := tree.reachable()
	for file := range tree.docs {
		if file != openAPISourceRoot && len(reached[file]) == 0 {
			r.ReportInput(snib.InputSite{File: "docs/openapi/" + file, Line: tree.docs[file].Line, Key: file}, invariants.ID{Call: "check", Finding: "violation", Key: file}, "docs/openapi/%s has nothing reachable from root.yaml", file)
		}
	}
}

var sourceRules = []invariants.Invariant{
	{Name: "openapi-sources-have-no-orphan-definitions", Claim: "Source definitions are reachable from the root.", Anchors: []invariants.Anchor{sourceRoot}, Check: openAPISourceNoOrphanDefinitions},
	{Name: "openapi-source-refs-resolve", Claim: "Every source reference resolves to a definition.", Anchors: []invariants.Anchor{sourceRoot}, Check: openAPISourceRefsResolve},
	{Name: "openapi-source-fragments-are-live", Claim: "Each source fragment contributes a reachable definition.", Anchors: []invariants.Anchor{sourceRoot}, Check: openAPISourceFragmentsAllLive},
}

var sourceRoot = invariants.File("docs/openapi/" + openAPISourceRoot)
