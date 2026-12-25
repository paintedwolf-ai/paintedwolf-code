package main

import (
	"go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/webresearch"
	"gopkg.in/yaml.v3"
)

func TestProviderWireProjections(t *testing.T) {
	catalog, err := webresearch.LoadCatalog()
	testutil.FailErr(t, "read shipped catalog", err)
	entries := catalog.Entries()
	providers, err := wireProviders(entries)
	testutil.FailErr(t, "project providers", err)
	var document struct {
		Components struct {
			Schemas map[string]struct {
				Enum []string `yaml:"enum"`
			} `yaml:"schemas"`
		} `yaml:"components"`
	}
	testutil.FailErr(t, "decode provider schema", yaml.Unmarshal(renderOpenAPIEnum(providers), &document))
	values := document.Components.Schemas["WebSearchProvider"].Enum
	if !slices.Equal(values, append(catalog.IDs(), "direct")) {
		t.Fatalf("unexpected wire IDs: %v", values)
	}
	source, err := renderGoProviderIDs(providers)
	testutil.FailErr(t, "render constants", err)
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, "providers.go", source, 0)
	testutil.FailErr(t, "parse provider constants", err)
	pkg, err := new(types.Config).Check("api", files, []*ast.File{file}, nil)
	testutil.FailErr(t, "check provider constants", err)
	for i, provider := range providers {
		id, ok := pkg.Scope().Lookup(provider.name).(*types.Const)
		if !ok || !types.Identical(id.Type(), pkg.Scope().Lookup("WebSearchProvider").Type()) || constant.StringVal(id.Val()) != values[i] {
			t.Fatalf("%s did not project %q", provider.name, values[i])
		}
	}
}

func TestProviderNamesRemainDistinct(t *testing.T) {
	entries := []webresearch.CatalogEntry{{ID: "web_api", GoConstSuffix: "WebAPI"}, {ID: "web_search"}}
	providers, err := wireProviders(entries)
	testutil.FailErr(t, "project providers", err)
	if providers[0].name != "WebSearchProviderWebAPI" || providers[1].name != "WebSearchProviderWebSearch" {
		t.Fatalf("unexpected names: %+v", providers)
	}
	for _, suffix := range []string{"WebSearch", "Direct", "bad-name"} {
		entries[0].GoConstSuffix = suffix
		if _, err := wireProviders(entries); err == nil {
			t.Fatalf("accepted invalid or repeated suffix %q", suffix)
		}
	}
}
