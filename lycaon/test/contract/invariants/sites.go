package invariants

import (
	"fmt"
	"go/token"
	"slices"
	"strconv"
	"strings"

	"github.com/paintedwolf-ai/snib"
	"gopkg.in/yaml.v3"
)

// ValuesAt binds values supplied by a single Go declaration to that declaration.
func ValuesAt(pos token.Pos, keys []string) []snib.Item {
	items := make([]snib.Item, 0, len(keys))
	for _, key := range keys {
		items = append(items, snib.GoItem(key, pos))
	}
	return items
}

// SetAt names values supplied by a single Go declaration. Repeated values
// count once.
func SetAt(name string, pos token.Pos, keys []string) snib.Side {
	return snib.Side{Name: name, Items: ValuesAt(pos, slices.Compact(slices.Sorted(slices.Values(keys))))}
}

// SetIn names values supplied by one line of a source file. Repeated values
// count once.
func SetIn(name, file string, line int, keys []string) snib.Side {
	side := snib.Side{Name: name}
	for _, key := range slices.Compact(slices.Sorted(slices.Values(keys))) {
		side.Items = append(side.Items, snib.InputItem(snib.InputSite{File: file, Line: line, Key: key}))
	}
	return side
}

// Document retains the coordinates of a YAML data source.
type Document struct {
	File string
	Node *yaml.Node
}

func YAML(r *Run, path string) Document {
	return Part(r.Corpus, "yaml sites "+path, func() (Document, error) {
		var doc yaml.Node
		if err := yaml.Unmarshal(r.Bytes(path), &doc); err != nil {
			return Document{}, err
		}
		if len(doc.Content) != 1 {
			return Document{}, fmt.Errorf("expected one document in %s", path)
		}
		return Document{path, doc.Content[0]}, nil
	})
}

func (d Document) Child(r *Run, keys ...string) Document {
	for _, key := range keys {
		if d.Node.Kind == yaml.SequenceNode {
			i, err := strconv.Atoi(key)
			if err != nil || i < 0 || i >= len(d.Node.Content) {
				r.Fatalf("%s:%d has no index %q", d.File, d.Node.Line, key)
			}
			d.Node = d.Node.Content[i]
			continue
		}
		if d.Node.Kind != yaml.MappingNode {
			r.Fatalf("%s:%d is not a mapping", d.File, d.Node.Line)
		}
		var child *yaml.Node
		for i := 0; i < len(d.Node.Content); i += 2 {
			if d.Node.Content[i].Value == key {
				child = d.Node.Content[i+1]
				break
			}
		}
		if child == nil {
			r.Fatalf("%s:%d has no %q", d.File, d.Node.Line, key)
		}
		d.Node = child
	}
	return d
}

// Items returns string sequence members in declaration order.
func (d Document) Items(r *Run) []snib.Item {
	if d.Node.Kind != yaml.SequenceNode {
		r.Fatalf("%s:%d is not a list", d.File, d.Node.Line)
	}
	return d.entries(r, 1)
}

// Keys returns mapping keys in declaration order.
func (d Document) Keys(r *Run) []snib.Item {
	if d.Node.Kind != yaml.MappingNode {
		r.Fatalf("%s:%d is not a mapping", d.File, d.Node.Line)
	}
	return d.entries(r, 2)
}

func (d Document) entries(r *Run, step int) []snib.Item {
	var items []snib.Item
	for i := 0; i < len(d.Node.Content); i += step {
		n := d.Node.Content[i]
		if n.Kind != yaml.ScalarNode || n.Tag != "!!str" {
			r.Fatalf("%s:%d is not a string", d.File, n.Line)
		}
		items = append(items, snib.InputItem(snib.InputSite{File: d.File, Line: n.Line, Key: n.Value}))
	}
	return items
}

func TextSite(file, text string, offset int, key string) snib.InputSite {
	return snib.InputSite{File: file, Line: 1 + strings.Count(text[:offset], "\n"), Key: key}
}

// WorkflowFiles selects the stock workflow declarations before resolution.
func WorkflowFiles(r *Run) []string {
	const packRoot = "lycaon/config/packs/painted-wolf"
	var files []string
	for _, f := range r.Tree(packRoot, ".yaml") {
		if strings.HasSuffix(f.Rel, "/workflow.yaml") {
			files = append(files, packRoot+"/"+f.Rel)
		}
	}
	r.Expect(len(files), "workflow manifests")
	return files
}
