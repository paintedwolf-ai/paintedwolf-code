package wirespec

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

type ClientMethod struct {
	File string
	Line int
}

type clientInterface struct {
	methods map[string]ClientMethod
	bases   []string
}

type clientImport struct{ path, name string }

// ReadFile reads one source file of the client contract.
type ReadFile func(path string) ([]byte, error)

// ParseTSClientMethods returns the members of LycaonClient declared in path,
// following local base interfaces. A property counts when it is a function, also
// through a type that the same file declares.
func ParseTSClientMethods(read ReadFile, path string) (map[string]ClientMethod, error) {
	return parseTSInterfaceMethods(read, path, "LycaonClient", make(map[string]bool))
}

func parseTSInterfaceMethods(read ReadFile, path, name string, visiting map[string]bool) (map[string]ClientMethod, error) {
	path = filepath.Clean(path)
	key := path + ":" + name
	if visiting[key] {
		return nil, fmt.Errorf("cyclic client interface inheritance: %s", key)
	}
	visiting[key] = true
	defer delete(visiting, key)
	interfaces, imports, err := readClientInterfaces(read, path)
	if err != nil {
		return nil, err
	}
	declaration, ok := interfaces[name]
	if !ok {
		return nil, fmt.Errorf("client interface %s not found in %s", name, path)
	}
	for _, base := range declaration.bases {
		parentPath, parentName := path, base
		if imported, ok := imports[base]; ok {
			if !strings.HasPrefix(imported.path, ".") {
				return nil, fmt.Errorf("client interface %s has nonlocal base %s", key, base)
			}
			parentPath, parentName = filepath.Join(filepath.Dir(path), imported.path), imported.name
		}
		methods, err := parseTSInterfaceMethods(read, parentPath, parentName, visiting)
		if err != nil {
			return nil, err
		}
		for method, site := range methods {
			declaration.methods[method] = site
		}
	}
	return declaration.methods, nil
}

func readClientInterfaces(read ReadFile, path string) (map[string]clientInterface, map[string]clientImport, error) {
	body, err := read(path)
	if err != nil {
		return nil, nil, err
	}
	language := grammars.DetectLanguageByName("typescript").Language()
	tree, err := tsparse.ParseWithin(context.Background(), language, body, 10*time.Second)
	if err != nil {
		return nil, nil, err
	}
	defer tree.Release()
	if tree.RootNode() == nil || tree.RootNode().HasErrorOrMissing() {
		return nil, nil, fmt.Errorf("invalid TypeScript client contract: %s", path)
	}
	interfaces := map[string]clientInterface{}
	imports := map[string]clientImport{}
	contract := clientTypes{language: language, body: body, aliases: map[string]*gotreesitter.Node{}}
	contract.readAliases(tree.RootNode())
	var visit func(*gotreesitter.Node)
	visit = func(node *gotreesitter.Node) {
		switch node.Type(language) {
		case "interface_declaration":
			name := clientNodeText(node.ChildByFieldName("name", language), body)
			// TypeScript merges every declaration of one name.
			declaration, declared := interfaces[name]
			if !declared {
				declaration.methods = map[string]ClientMethod{}
			}
			if members := node.ChildByFieldName("body", language); members != nil {
				for i := 0; i < members.NamedChildCount(); i++ {
					member := members.NamedChild(i)
					if contract.isMethod(member, map[string]bool{}) {
						declaration.methods[clientNodeText(member.ChildByFieldName("name", language), body)] = ClientMethod{filepath.ToSlash(path), int(member.StartPoint().Row) + 1}
					}
				}
			}
			for i := 0; i < node.NamedChildCount(); i++ {
				child := node.NamedChild(i)
				if child.Type(language) == "extends_type_clause" {
					for j := 0; j < child.NamedChildCount(); j++ {
						declaration.bases = append(declaration.bases, clientNodeText(child.NamedChild(j), body))
					}
				}
			}
			interfaces[name] = declaration
			return
		case "import_statement":
			source := strings.Trim(clientNodeText(node.ChildByFieldName("source", language), body), "\"'")
			var collect func(*gotreesitter.Node)
			collect = func(part *gotreesitter.Node) {
				if part.Type(language) == "import_specifier" {
					name := clientNodeText(part.ChildByFieldName("name", language), body)
					alias := clientNodeText(part.ChildByFieldName("alias", language), body)
					if alias == "" {
						alias = name
					}
					imports[alias] = clientImport{source, name}
					return
				}
				for i := 0; i < part.NamedChildCount(); i++ {
					collect(part.NamedChild(i))
				}
			}
			collect(node)
			return
		}
		for i := 0; i < node.NamedChildCount(); i++ {
			visit(node.NamedChild(i))
		}
	}
	visit(tree.RootNode())
	return interfaces, imports, nil
}

// clientTypes knows the type aliases of one file.
type clientTypes struct {
	language *gotreesitter.Language
	body     []byte
	aliases  map[string]*gotreesitter.Node
}

func (c clientTypes) readAliases(node *gotreesitter.Node) {
	if node.Type(c.language) == "type_alias_declaration" {
		c.aliases[clientNodeText(node.ChildByFieldName("name", c.language), c.body)] = node.ChildByFieldName("value", c.language)
	}
	for i := range node.NamedChildCount() {
		c.readAliases(node.NamedChild(i))
	}
}

// isMethod accepts a method, and a property whose declared type is a function,
// alone, in parentheses, in a union or behind an alias. seen holds the aliases
// on the way, which may refer to themselves.
func (c clientTypes) isMethod(member *gotreesitter.Node, seen map[string]bool) bool {
	switch member.Type(c.language) {
	case "method_signature", "function_type":
		return true
	case "property_signature":
		declared := member.ChildByFieldName("type", c.language)
		return declared != nil && c.isMethod(declared, seen)
	case "generic_type":
		return c.isMethod(member.ChildByFieldName("name", c.language), seen)
	case "type_identifier":
		name := clientNodeText(member, c.body)
		if value := c.aliases[name]; value != nil && !seen[name] {
			seen[name] = true
			return c.isMethod(value, seen)
		}
	case "type_annotation", "parenthesized_type", "union_type":
		for i := range member.NamedChildCount() {
			if c.isMethod(member.NamedChild(i), seen) {
				return true
			}
		}
	}
	return false
}

func clientNodeText(node *gotreesitter.Node, body []byte) string {
	if node == nil {
		return ""
	}
	return string(body[node.StartByte():node.EndByte()])
}
