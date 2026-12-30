package lockfile

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Each file locks one project that requires left and right. Both need shared
// 1, right also needs deep, which needs shared 2 and right again. Nothing
// requires alone.
var locks = map[string]string{
	"package-lock.json": `{"lockfileVersion": 3, "packages": {
 "": {"name": "app", "version": "1.0.0", "dependencies": {"left": "^1.0.0"}, "devDependencies": {"right": "^1.0.0"}},
 "node_modules/left": {"version": "1.0.0", "dependencies": {"shared": "^1.0.0"}, "optionalDependencies": {"absent": "^1.0.0"}},
 "node_modules/right": {"version": "1.0.0", "dependencies": {"shared": "^1.0.0", "deep": "^1.0.0"}},
 "node_modules/shared": {"version": "1.0.0"},
 "node_modules/deep": {"version": "1.0.0", "dependencies": {"shared": "^2.0.0", "right": "^1.0.0"}},
 "node_modules/deep/node_modules/shared": {"version": "2.0.0"},
 "node_modules/alone": {"version": "1.0.0"}}}`,
	"pnpm-lock.yaml": `lockfileVersion: '9.0'
importers:
  .:
    dependencies:
      left:
        specifier: ^1.0.0
        version: 1.0.0(shared@1.0.0)
      own:
        specifier: workspace:*
        version: link:packages/own
    devDependencies:
      right:
        specifier: ^1.0.0
        version: 1.0.0
packages:
  deep@https://example.org/deep.tgz:
    version: 1.0.0
snapshots:
  left@1.0.0(shared@1.0.0):
    dependencies:
      own: link:packages/own
      shared: 1.0.0
  right@1.0.0:
    dependencies:
      deep: https://example.org/deep.tgz
      renamed: shared@1.0.0
  shared@1.0.0: {}
  shared@2.0.0: {}
  deep@https://example.org/deep.tgz:
    dependencies:
      right: 1.0.0
    optionalDependencies:
      shared: 2.0.0
  alone@1.0.0: {}
`,
	"uv.lock": `version = 1
[[package]]
name = "app"
version = "1.0.0"
source = { editable = "." }
dependencies = [{ name = "left" }]
[package.dev-dependencies]
dev = [{ name = "right" }]
[[package]]
name = "left"
version = "1.0.0"
source = { registry = "https://pypi.org/simple" }
dependencies = [{ name = "shared", version = "1.0.0", source = { registry = "https://pypi.org/simple" } }]
[[package]]
name = "right"
version = "1.0.0"
source = { registry = "https://pypi.org/simple" }
dependencies = [{ name = "deep" }, { name = "shared", version = "1.0.0" }]
[[package]]
name = "shared"
version = "1.0.0"
source = { registry = "https://pypi.org/simple" }
[[package]]
name = "shared"
version = "2.0.0"
source = { registry = "https://pypi.org/simple" }
[[package]]
name = "deep"
version = "1.0.0"
source = { registry = "https://pypi.org/simple" }
dependencies = [{ name = "shared", version = "2.0.0" }, { name = "right" }]
[[package]]
name = "alone"
version = "1.0.0"
source = { registry = "https://pypi.org/simple" }
`,
	"Cargo.lock": `version = 4
[[package]]
name = "app"
version = "1.0.0"
dependencies = ["left", "right"]
[[package]]
name = "left"
version = "1.0.0"
source = "registry+https://github.com/rust-lang/crates.io-index"
dependencies = ["shared 1.0.0"]
[[package]]
name = "right"
version = "1.0.0"
source = "registry+https://github.com/rust-lang/crates.io-index"
dependencies = ["deep", "shared 1.0.0 (registry+https://github.com/rust-lang/crates.io-index)"]
[[package]]
name = "shared"
version = "1.0.0"
source = "registry+https://github.com/rust-lang/crates.io-index"
[[package]]
name = "shared"
version = "2.0.0"
source = "registry+https://github.com/rust-lang/crates.io-index"
[[package]]
name = "deep"
version = "1.0.0"
source = "registry+https://github.com/rust-lang/crates.io-index"
dependencies = ["right", "shared 2.0.0"]
[[package]]
name = "alone"
version = "1.0.0"
source = "registry+https://github.com/rust-lang/crates.io-index"
`,
}

func TestLockedPackagesNameTheRequirementsThatBringThemIn(t *testing.T) {
	left, right := Package{"left", "1.0.0"}, Package{"right", "1.0.0"}
	want := map[Package][]Package{
		left:                {left},
		right:               {right},
		{"shared", "1.0.0"}: {left, right},
		{"shared", "2.0.0"}: {right},
		{"deep", "1.0.0"}:   {right},
		{"alone", "1.0.0"}:  {},
	}
	files := map[string]string{"web/npm-shrinkwrap.json": locks["package-lock.json"]}
	for file, text := range locks {
		files[file] = text
	}
	if len(files) != len(formats) {
		t.Fatalf("%d lock files for %d formats", len(files), len(formats))
	}
	for file, text := range files {
		t.Run(file, func(t *testing.T) {
			graph, err := Parse(file, []byte(text))
			testutil.FailErr(t, "parse", err)
			for p, requirements := range want {
				if got, locked := graph.BroughtInBy(p); !locked || !slices.Equal(got, requirements) {
					t.Errorf("%v is brought in by %v (locked %v), want %v", p, got, locked, requirements)
				}
			}
			if got, locked := graph.BroughtInBy(Package{"shared", "3.0.0"}); locked {
				t.Errorf("a version that is not locked is brought in by %v", got)
			}
		})
	}
}

// A file that states its requirements in another way is refused, not read as
// one that requires nothing.
func TestUnreadLayoutsAreRefused(t *testing.T) {
	for file, text := range map[string]string{
		"package-lock.json": `{"lockfileVersion": 1, "dependencies": {"left": {"version": "1.0.0"}}}`,
		"pnpm-lock.yaml":    "lockfileVersion: '6.0'\npackages:\n  /left@1.0.0: {}\n",
		"yarn.lock":         "left@^1.0.0:\n  version \"1.0.0\"\n",
	} {
		if _, err := Parse(file, []byte(text)); !errors.Is(err, ErrFormat) {
			t.Errorf("%s: %v, want %v", file, err, ErrFormat)
		}
	}
	if _, err := Parse("Cargo.lock", []byte("[[package]]\nname = \"app\"\nversion = \"1.0.0\"\ndependencies = [\"gone\"]\n")); err == nil {
		t.Error("a requirement the lock file does not hold is ignored")
	}
}

func TestSourcesKeepEqualVersionsOnSeparateDependencyPaths(t *testing.T) {
	for file, lock := range map[string]string{
		"Cargo.lock": `version = 4
[[package]]
name = "app"
version = "1"
dependencies = ["left", "right"]
[[package]]
name = "left"
version = "1"
source = "registry+a"
dependencies = ["bridge 1 (registry+a)"]
[[package]]
name = "right"
version = "1"
source = "registry+a"
dependencies = ["bridge 1 (registry+b)"]
[[package]]
name = "bridge"
version = "1"
source = "registry+a"
dependencies = ["leaf"]
[[package]]
name = "bridge"
version = "1"
source = "registry+b"
[[package]]
name = "leaf"
version = "1"
source = "registry+a"`,
		"uv.lock": `version = 1
[[package]]
name = "app"
version = "1"
source = { editable = "." }
dependencies = [{name="left"}, {name="right"}]
[[package]]
name = "left"
version = "1"
source = { registry = "a" }
dependencies = [{name="bridge",version="1",source={ registry="a" }}]
[[package]]
name = "right"
version = "1"
source = { registry = "a" }
dependencies = [{name="bridge",version="1",source={ registry="b" }}]
[[package]]
name = "bridge"
version = "1"
source = { registry = "b" }
[[package]]
name = "bridge"
version = "1"
source = { registry = "a" }
dependencies = [{name="leaf"}]
[[package]]
name = "leaf"
version = "1"
source = { registry = "a" }`,
	} {
		t.Run(file, func(t *testing.T) {
			graph, err := Parse(file, []byte(lock))
			testutil.FailErr(t, "parse", err)
			for name, want := range map[string][]Package{
				"leaf":   {{"left", "1"}},
				"bridge": {{"left", "1"}, {"right", "1"}},
			} {
				got, locked := graph.BroughtInBy(Package{name, "1"})
				if !locked || !slices.Equal(got, want) {
					t.Errorf("%s: got %v, want %v", name, got, want)
				}
			}
		})
	}
}

func TestAliasedRequirementsRetainEveryImportName(t *testing.T) {
	for file, lock := range map[string]string{
		"package-lock.json": `{"lockfileVersion":3,"packages":{
 "":{"dependencies":{"short":"npm:long@1","other":"npm:long@1"}},
 "node_modules/short":{"name":"long","version":"1","dependencies":{"leaf":"1"}},
 "node_modules/other":{"name":"long","version":"1","dependencies":{"leaf":"1"}},
 "node_modules/leaf":{"version":"1"}}}`,
		"pnpm-lock.yaml": `lockfileVersion: '9.0'
importers:
  .:
    dependencies:
      short: { version: long@1 }
      other: { version: long@1 }
snapshots:
  long@1:
    dependencies: { leaf: '1' }
  leaf@1: {}`,
	} {
		t.Run(file, func(t *testing.T) {
			graph, err := Parse(file, []byte(lock))
			testutil.FailErr(t, "parse", err)
			for _, name := range []string{"long", "leaf"} {
				got, locked := graph.BroughtInBy(Package{name, "1"})
				if !locked || !slices.Equal(got, []Package{{"other", "1"}, {"short", "1"}}) {
					t.Errorf("%s: got %v, want both aliases", name, got)
				}
			}
		})
	}
}

func TestLockPathsStayWithinTheInstallation(t *testing.T) {
	for file, text := range map[string]string{
		"package-lock.json": `{"lockfileVersion":3,"packages":{
 "packages/app":{"dependencies":{"left":"1"}},
 "packages/node_modules/left":{"version":"1","dependencies":{"leaf":"1"}},
 "packages/node_modules/leaf":{"version":"1"},
 "node_modules/left":{"version":"2","dependencies":{"leaf":"2"}},
 "node_modules/leaf":{"version":"2"}}}`,
		"pnpm-lock.yaml": `lockfileVersion: '9.0'
importers:
  .:
    dependencies:
      left: {version: '1'}
snapshots:
  left@1:
    dependencies: { leaf: '1' }
  leaf@1: {}
---
lockfileVersion: '9.0'
snapshots:
  left@1:
    dependencies: { leaf: '2' }
  leaf@2: {}`,
	} {
		t.Run(file, func(t *testing.T) {
			graph, err := Parse(file, []byte(text))
			testutil.FailErr(t, "parse", err)
			for version, want := range map[string][]Package{"1": {{"left", "1"}}, "2": {}} {
				got, locked := graph.BroughtInBy(Package{"leaf", version})
				if !locked || !slices.Equal(got, want) {
					t.Errorf("leaf %s: got %v, want %v", version, got, want)
				}
			}
		})
	}
}

func TestMissingMandatoryDependencyLeavesTheLockIncomplete(t *testing.T) {
	for _, field := range []string{"dependencies", "devDependencies"} {
		for file, text := range map[string]string{
			"package-lock.json": `{"lockfileVersion":3,"packages":{"":{"` + field + `":{"missing":"1"}}}}`,
			"pnpm-lock.yaml":    "lockfileVersion: '9.0'\nimporters:\n  .:\n    " + field + ": {missing: {version: '1'}}\n",
		} {
			if _, err := Parse(file, []byte(text)); err == nil {
				t.Errorf("%s: missing %s entry treated as optional", file, field)
			}
		}
	}
	if _, err := Parse("pnpm-lock.yaml", []byte("lockfileVersion: '9.0'\nsnapshots:\n  left@1:\n    dependencies: {missing: '1'}\n")); err == nil {
		t.Error("missing transitive dependency treated as optional")
	}
}
