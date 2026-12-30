package sourceparse

import (
	"maps"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// goLayouts are Go projects as the go command reads them. Each caller calls
// functions of another package, and a package it does not import declares
// functions of the same names.
func goLayouts() map[string]identityFixture {
	const manifest = "module example.com/shop\n\ngo 1.27\n"
	const caller = "cmd/shop/main.go"
	shop := func(main string, more workspace) workspace {
		w := workspace{
			"go.mod":         manifest,
			caller:           main,
			"store/open.go":  "package store\n\nfunc Open() { check() }\n",
			"store/close.go": "package store\n\nfunc Close() { check() }\n",
			"store/check.go": "package store\n\nfunc check() {}\n",
			"other/store.go": "package other\n\nfunc Open() {}\nfunc Close() {}\nfunc Print() {}\n",
		}
		maps.Copy(w, more)
		return w
	}
	const both = "package main\n\nimport \"example.com/shop/store\"\n\nfunc main() {\n\tstore.Open()\n\tstore.Close()\n}\n"
	const lib = "package main\n\nimport \"example.org/lib\"\n\nfunc main() { lib.Print() }\n"
	const libFile = "package lib\n\nfunc Print() {}\n"
	const libModule = "module example.org/lib\n\ngo 1.27\n"
	const requires = manifest + "\nrequire example.org/lib v1.0.0\n"
	none := []string{}
	loose := shop(both, nil)
	delete(loose, "go.mod")
	return map[string]identityFixture{
		"go package of several files": {shop(both, nil), caller, []string{"store/close.go", "store/open.go"}},
		"go without a module":         {loose, caller, none},
		"go malformed module":         {shop(both, workspace{"go.mod": manifest + "require (\n"}), caller, none},
		"go package named unlike its directory": {shop("package main\n\nimport (\n\t\"example.com/shop/go-paper\"\n\t\"example.com/shop/store\"\n)\n\nfunc main() {\n\tpaper.Print()\n\tstore.Open()\n}\n",
			workspace{"go-paper/print.go": "package paper\n\nfunc Print() {}\n"}), caller, []string{"go-paper/print.go", "store/open.go"}},
		"go major version directory": {shop("package main\n\nimport \"example.com/shop/api/v2\"\n\nfunc main() { api.Call() }\n",
			workspace{"api/call.go": "package api\n\nfunc Call() {}\n", "api/v2/call.go": "package api\n\nfunc Call() {}\n"}), caller, []string{"api/v2/call.go"}},
		"go named import": {shop("package main\n\nimport shelf \"example.com/shop/store\"\n\nfunc main() { shelf.Open() }\n", nil), caller, []string{"store/open.go"}},
		"go shadowed import": {shop("package main\n\nimport \"example.com/shop/store\"\n\ntype door struct{}\n\nfunc (door) Open() {}\n\n"+
			"func param(a, store door) { store.Open() }\n"+
			"func ranged(doors []door) {\n\tfor _, store := range doors {\n\t\tstore.Open()\n\t}\n}\n"+
			"func received(doors chan door) {\n\tselect {\n\tcase store := <-doors:\n\t\tstore.Open()\n\t}\n}\n"+
			"func switched(v any) {\n\tswitch store := v.(type) {\n\tcase door:\n\t\tstore.Open()\n\t}\n}\n"+
			"func (store door) receiver() { store.Open() }\n"+
			"func result() (store door) { store.Open(); return }\n"+
			"func main() {\n\t{\n\t\tstore := door{}\n\t\tstore.Open()\n\t}\n\tstore.Close()\n}\n", nil), caller, []string{"store/close.go"}},
		"go nested module": {shop(lib, workspace{"go.mod": requires, "lib/go.mod": libModule, "lib/print.go": libFile}), caller, none},
		"go path inside a nested module": {shop("package main\n\nimport \"example.com/shop/lib\"\n\nfunc main() { lib.Print() }\n",
			workspace{"lib/go.mod": libModule, "lib/print.go": libFile}), caller, none},
		"go local replacement": {shop(lib, workspace{"go.mod": requires + "\nreplace example.org/lib => ./lib\n", "lib/go.mod": libModule, "lib/print.go": libFile}),
			caller, []string{"lib/print.go"}},
		"go workspace": {workspace{
			"go.work": "go 1.27\n\nuse (\n\t./lib\n\t./shop\n)\n", "shop/go.mod": requires, "shop/main.go": lib,
			"lib/go.mod": libModule, "lib/print.go": libFile, "other/print.go": libFile,
		}, "shop/main.go", []string{"lib/print.go"}},
		"go module outside the workspace": {workspace{
			"go.work": "go 1.27\n\nuse ./lib\n", "shop/go.mod": requires, "shop/main.go": lib,
			"lib/go.mod": libModule, "lib/print.go": libFile,
		}, "shop/main.go", none},
		"go vendored package": {shop(lib, workspace{
			"go.mod": requires, "vendor/modules.txt": "# example.org/lib v1.0.0\n## explicit; go 1.27\nexample.org/lib\n", "vendor/example.org/lib/print.go": libFile,
		}), caller, []string{"vendor/example.org/lib/print.go"}},
		"go internal package": {shop("package main\n\nimport \"example.com/shop/internal/disk\"\n\nfunc main() { disk.Sync() }\n",
			workspace{"internal/disk/sync.go": "package disk\n\nfunc Sync() {}\n"}), caller, []string{"internal/disk/sync.go"}},
		"go internal package of another tree": {shop("package main\n\nimport \"example.com/shop/store/internal/disk\"\n\nfunc main() { disk.Sync() }\n",
			workspace{"store/internal/disk/sync.go": "package disk\n\nfunc Sync() {}\n"}), caller, none},
		"go external test package": {shop(both, workspace{
			"store/export_test.go": "package store\n\nfunc Check() { check() }\n",
			"store/store_test.go":  "package store_test\n\nimport (\n\t\"testing\"\n\n\t\"example.com/shop/store\"\n)\n\nfunc TestOpen(t *testing.T) {\n\tstore.Open()\n\tstore.Check()\n}\n",
		}), "store/store_test.go", []string{"store/export_test.go", "store/open.go"}},
		"go function of a test file": {shop("package main\n\nimport \"example.com/shop/store\"\n\nfunc main() { store.Check() }\n",
			workspace{"store/export_test.go": "package store\n\nfunc Check() { check() }\n"}), caller, none},
		"go function per platform": {shop("package main\n\nimport \"example.com/shop/disk\"\n\nfunc main() { disk.Sync() }\n",
			workspace{"disk/sync_linux.go": "package disk\n\nfunc Sync() {}\n", "disk/sync_darwin.go": "package disk\n\nfunc Sync() {}\n"}), caller, none},
	}
}

// A manifest that cannot be used leaves its imports undecided, and the answer
// names it.
func TestUnreadModuleIsAStatedGap(t *testing.T) {
	layouts := goLayouts()
	fx := layouts["go package of several files"]
	for name, files := range map[string]workspace{
		"parse_error": layouts["go malformed module"].files,
		"oversized":   oversizedCopy(fx.files, "go.mod"),
	} {
		snap := loadCallsSnapshot(t, files, nil)
		if got := resolutionReasonsByPath(t, snap)[fx.caller]; got[string(relation.ReasonOriginLeftOut)] != 2 {
			t.Errorf("%s: reasons %v", name, got)
		}
		if !hasDiagnostic(t, snap, name, "go.mod") {
			t.Errorf("%s: no diagnostic for the manifest", name)
		}
		if complete, ok := pathCoverageComplete(t, snap, "go.mod", "calls"); !ok || complete {
			t.Errorf("%s: calls are called complete", name)
		}
		var named bool
		for _, d := range leftOutDiagnostics(t, snap) {
			named = named || d.Lang == "go" && len(d.Paths) == 1 && d.Paths[0] == "go.mod" && len(d.Causes) == 1 && d.Causes[0] == name
		}
		if !named {
			t.Errorf("%s: left-out origins do not name the manifest: %+v", name, leftOutDiagnostics(t, snap))
		}
	}
}
