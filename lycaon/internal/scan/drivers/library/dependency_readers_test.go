package library

import (
	"archive/zip"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/osv-scalibr/extractor/filesystem"
	fslist "github.com/google/osv-scalibr/extractor/filesystem/list"
	"github.com/google/osv-scalibr/extractor/filesystem/simplefileapi"
	pluginconfig "github.com/google/osv-scalibr/plugin/config"
	"github.com/google/osv-scalibr/plugin/list"

	"github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/testutil"
)

// lockSample is a lock file of one reader that holds the package, and a text
// of the same name that is no whole lock file.
type lockSample struct {
	ecosystem, pkg, file, body, broken string
}

var lockSamples = map[string]lockSample{
	"rust/cargolock": {"crates.io", "bad", "Cargo.lock", "version = 3\n\n[[package]]\nname = \"bad\"\nversion = \"1.0.0\"\n", "[[package]\nname = "},
	"ruby/gemfilelock": {
		"RubyGems", "bad", "Gemfile.lock", "GEM\n  remote: https://rubygems.org/\n  specs:\n    bad (1.0.0)\n\nPLATFORMS\n  ruby\n\nDEPENDENCIES\n  bad\n",
		"GEM\n  specs:\n<<<<<<< HEAD\n    bad (1.0.0)\n=======\n    bad (1.1.0)\n>>>>>>> other\n",
	},
	"php/composerlock":         {"Packagist", "example/bad", "composer.lock", `{"packages": [{"name": "example/bad", "version": "1.0.0"}], "packages-dev": []}`, `{"packages": [{`},
	"dotnet/packageslockjson":  {"NuGet", "Bad", "packages.lock.json", `{"version": 1, "dependencies": {"net8.0": {"Bad": {"type": "Direct", "resolved": "1.0.0"}}}}`, `{"version": 1, "dependencies`},
	"dotnet/packagesconfig":    {"NuGet", "Bad", "packages.config", `<packages><package id="Bad" version="1.0.0" /></packages>`, `<packages><package id=`},
	"dotnet/depsjson":          {"NuGet", "Bad", "App.deps.json", `{"libraries": {"Bad/1.0.0": {"type": "package"}}}`, `{"libraries": {"Bad/`},
	"dotnet/projectassetsjson": {"NuGet", "Bad", "project.assets.json", `{"version": 3, "libraries": {"Bad/1.0.0": {"type": "package"}}}`, `{"version": 3, "libr`},
	"dart/pubspec":             {"Pub", "bad", "pubspec.lock", "packages:\n  bad:\n    dependency: \"direct main\"\n    source: hosted\n    version: \"1.0.0\"\n", "packages: [\n"},
	"elixir/mixlock": {
		"Hex", "bad", "mix.lock", "%{\n  \"bad\": {:hex, :bad, \"1.0.0\", \"aaaa\", [:mix], [], \"hexpm\", \"bbbb\"},\n}\n",
		"%{\n  \"other\": {:hex, :other, \"1.0.0\", \"aaaa\", [:mix], [], \"hexpm\", \"bbbb\"},\n  \"bad\": {:hex, :bad,",
	},
	"swift/packageresolved": {
		"SwiftURL", "github.com/example/bad", "Package.resolved",
		`{"version": 2, "pins": [{"identity": "bad", "location": "https://github.com/example/bad.git", "state": {"version": "1.0.0"}}]}`, `{"version": 2, "pins": [`,
	},
	"javascript/packagelockjson": {"npm", "bad", "package-lock.json", `{"lockfileVersion": 3, "packages": {"node_modules/bad": {"version": "1.0.0"}}}`, `{"lockfileVersion": 3, `},
	"javascript/pnpmlock":        {"npm", "bad", "pnpm-lock.yaml", "lockfileVersion: 5.4\npackages:\n  /bad/1.0.0:\n    resolution: {integrity: sha512-aaaa}\n", "packages: [\n"},
	"javascript/yarnlock": {
		"npm", "bad", "yarn.lock", "# yarn lockfile v1\n\nbad@^1.0.0:\n  version \"1.0.0\"\n  resolved \"https://registry.yarnpkg.com/bad/-/bad-1.0.0.tgz#aaaa\"\n",
		"# yarn lockfile v1\n\n<<<<<<< HEAD\nbad@^1.0.0:\n=======\n",
	},
	"javascript/bunlock":                 {"npm", "bad", "bun.lock", `{"lockfileVersion": 1, "packages": {"bad": ["bad@1.0.0", "", {}, "sha512-aaaa"]}}`, `{"lockfileVersion": 1, `},
	"python/pipfilelock":                 {"PyPI", "bad", "Pipfile.lock", `{"default": {"bad": {"version": "==1.0.0"}}, "develop": {}}`, `{"default": {`},
	"python/pdmlock":                     {"PyPI", "bad", "pdm.lock", "[[package]]\nname = \"bad\"\nversion = \"1.0.0\"\n", "[[package]\n"},
	"python/poetrylock":                  {"PyPI", "bad", "poetry.lock", "[[package]]\nname = \"bad\"\nversion = \"1.0.0\"\n", "[[package]\n"},
	"python/pylock":                      {"PyPI", "bad", "pylock.toml", "lock-version = \"1.0\"\n[[packages]]\nname = \"bad\"\nversion = \"1.0.0\"\n", "[[packages]\n"},
	"python/uvlock":                      {"PyPI", "bad", "uv.lock", "version = 1\n[[package]]\nname = \"bad\"\nversion = \"1.0.0\"\nsource = { registry = \"https://pypi.org/simple\" }\n", "[[package]\n"},
	"go/gomod":                           {"Go", "example.com/bad", "go.mod", "module example.com/app\n\ngo 1.21\n\nrequire example.com/bad v1.0.0\n", "module example.com/app\nrequire (((\n"},
	"java/gradlelockfile":                {"Maven", "org.example:bad", "gradle.lockfile", "# comment\norg.example:bad:1.0.0=compileClasspath\nempty=\n", "<<<<<<< HEAD\norg.example\n"},
	"java/gradleverificationmetadataxml": {"Maven", "org.example:bad", "gradle/verification-metadata.xml", `<verification-metadata><components><component group="org.example" name="bad" version="1.0.0"/></components></verification-metadata>`, `<verification-metadata><comp`},
}

// unlockedReaders read source files and manifests, which a person writes and
// which need not resolve a version.
var unlockedReaders = []string{
	"bazel/aspect", "go/gowork", "go/vendormodules", "java/gradleversioncatalog", "java/pomxml", "javascript/denojson", "javascript/denotssource",
	"javascript/packagejson", "python/condameta", "python/ipythoninstall", "python/pyprojecttoml", "python/requirements", "python/setup", "python/setupcfg",
}

// advisoryExport packs one advisory for version 1.0.0 of each named package.
func advisoryExport(t *testing.T, packages map[string][]string) string {
	t.Helper()
	dir := t.TempDir()
	for ecosystem, names := range packages {
		folder := filepath.Join(dir, "osv-scalibr", ecosystem)
		testutil.FailErr(t, "create folder", os.MkdirAll(folder, 0o750))
		out, err := os.Create(filepath.Join(folder, "all.zip"))
		testutil.FailErr(t, "create export", err)
		archive := zip.NewWriter(out)
		for _, name := range names {
			entry, err := archive.Create("TEST-1.json")
			testutil.FailErr(t, "add advisory", err)
			testutil.FailErr(t, "write advisory", json.NewEncoder(entry).Encode(map[string]any{
				"id": "GHSA-aaaa-bbbb-cccc", "modified": "2026-01-01T00:00:00Z", "summary": "test",
				"affected": []any{map[string]any{"package": map[string]any{"ecosystem": ecosystem, "name": name}, "versions": []string{"1.0.0"}}},
			}))
		}
		testutil.FailErr(t, "close export", archive.Close())
		testutil.FailErr(t, "close export file", out.Close())
	}
	return dir
}

// scanDependencies scans a project of these files, and returns the files with
// findings and the files with gaps.
func scanDependencies(t *testing.T, advisories string, files map[string]string) (result *scanoutput.Result, found, gaps []string, err error) {
	t.Helper()
	project := t.TempDir()
	for name, body := range files {
		path := filepath.Join(project, filepath.FromSlash(name))
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o750))
		testutil.FailErr(t, "write "+name, os.WriteFile(path, []byte(body), 0o600))
	}
	result, err = NewProvisionedScalibrScanner("test-sca", advisories).Run(t.Context(), scan.ScanRequest{ProjectDir: project})
	if err != nil {
		return nil, nil, nil, err
	}
	scanoutput.NormalizeResultPaths(result, project)
	for _, finding := range result.Findings {
		for _, location := range finding.Locations {
			found = append(found, location.URI)
		}
	}
	for _, gap := range result.Warnings {
		gaps = append(gaps, gap.File)
	}
	return result, slices.Compact(slices.Sorted(slices.Values(found))), slices.Compact(slices.Sorted(slices.Values(gaps))), nil
}

// Every reader of a lock file finds the vulnerable package in a good file, and
// a file that it cannot read whole is a gap.
func TestEveryLockFileIsCheckedOrNamed(t *testing.T) {
	t.Parallel()
	readers, err := list.FromNames(dependencyReaders(), &pluginconfig.PluginConfig{ClientFactories: advisoryClients()})
	testutil.FailErr(t, "list readers", err)
	for _, reader := range readers {
		if _, source := fslist.SourceCode[reader.Name()]; !source {
			continue
		}
		if _, reads := reader.(filesystem.Extractor); !reads || slices.Contains(unlockedReaders, reader.Name()) {
			continue
		}
		if _, ok := lockSamples[reader.Name()]; !ok {
			t.Errorf("%s has no sample", reader.Name())
		}
	}
	for name, sample := range lockSamples {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			advisories := advisoryExport(t, map[string][]string{sample.ecosystem: {sample.pkg}})
			_, found, gaps, err := scanDependencies(t, advisories, map[string]string{sample.file: sample.body})
			testutil.FailErr(t, "scan the good file", err)
			if !slices.Equal(found, []string{sample.file}) || len(gaps) != 0 {
				t.Errorf("good file: findings in %v, gaps %v", found, gaps)
			}
			for kind, body := range map[string]string{"broken": sample.broken, "null": "null\n"} {
				_, _, gaps, err := scanDependencies(t, advisories, map[string]string{sample.file: body})
				testutil.FailErr(t, "scan the "+kind+" file", err)
				if !slices.Equal(gaps, []string{sample.file}) {
					t.Errorf("%s file: gaps %v", kind, gaps)
				}
			}
		})
	}
}

// A reader that leaves the scan leaves its files behind as gaps, so their
// findings never count as fixed.
func TestAReaderThatIsGoneLeavesNamedGaps(t *testing.T) {
	t.Parallel()
	files, err := newDependencyFiles(nil, &pluginconfig.PluginConfig{ClientFactories: advisoryClients()})
	testutil.FailErr(t, "list files", err)
	var want []string
	for reader, sample := range lockSamples {
		path := filepath.Join(t.TempDir(), sample.file)
		testutil.FailErr(t, "write "+sample.file, os.WriteFile(path, []byte(sample.body), 0o600))
		info, err := os.Stat(path)
		testutil.FailErr(t, "look at "+sample.file, err)
		name := reader + "/" + sample.file
		files.observe(simplefileapi.New(name, info))
		want = append(want, name)
	}
	var got []string
	for _, gap := range files.gaps(nil) {
		got = append(got, gap.File)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("gaps = %v, want %v", got, want)
	}
}

// A database that cannot be loaded leaves only its own files unchecked, and
// without any database there was no scan.
func TestAdvisoriesThatCannotBeLoaded(t *testing.T) {
	t.Parallel()
	rust, npm := lockSamples["rust/cargolock"], lockSamples["javascript/packagelockjson"]
	files := map[string]string{rust.file: rust.body, npm.file: npm.body}
	advisories := advisoryExport(t, map[string][]string{npm.ecosystem: {npm.pkg}})
	result, found, gaps, err := scanDependencies(t, advisories, files)
	testutil.FailErr(t, "scan", err)
	if !slices.Equal(found, []string{npm.file}) || !slices.Equal(gaps, []string{rust.file}) {
		t.Errorf("findings in %v, gaps %v", found, gaps)
	}
	if read := slices.Sorted(maps.Keys(result.ReadFiles())); !slices.Equal(read, []string{npm.file}) {
		t.Errorf("read files = %v: a finding elsewhere would count as fixed", read)
	}
	if _, _, _, err := scanDependencies(t, t.TempDir(), files); err == nil {
		t.Error("a scan that checked nothing completed")
	}
}

// A lock file that was read answers for the manifests it resolves and for no
// other file.
func TestManifestsBesideTheirLockFile(t *testing.T) {
	t.Parallel()
	const (
		crate   = "[package]\nname = \"app\"\nversion = \"0.1.0\"\n"
		project = `<Project Sdk="Microsoft.NET.Sdk"></Project>`
	)
	rust, nuget := lockSamples["rust/cargolock"], lockSamples["dotnet/packageslockjson"]
	for name, tc := range map[string]struct {
		files map[string]string
		gaps  []string
	}{
		"workspace":   {map[string]string{"app/Cargo.lock": rust.body, "app/Cargo.toml": crate, "app/crates/a/Cargo.toml": crate}, nil},
		"elsewhere":   {map[string]string{"app/Cargo.lock": rust.body, "Cargo.toml": crate, "application/Cargo.toml": crate}, []string{"Cargo.toml", "application/Cargo.toml"}},
		"broken lock": {map[string]string{"Cargo.lock": rust.broken, "Cargo.toml": crate}, []string{"Cargo.lock", "Cargo.toml"}},
		"no lock":     {map[string]string{"Cargo.toml": crate}, []string{"Cargo.toml"}},
		"other kind":  {map[string]string{"Package.resolved": lockSamples["swift/packageresolved"].body, "Podfile.lock": "PODS:\n"}, []string{"Podfile.lock"}},
		"shared versions": {map[string]string{
			"Directory.Packages.props": project, "a/a.csproj": project, "a/packages.lock.json": nuget.body, "b/b.csproj": project, "b/packages.lock.json": nuget.body,
		}, nil},
		"one project without a lock": {map[string]string{
			"Directory.Packages.props": project, "a/a.csproj": project, "a/packages.lock.json": nuget.body, "b/b.csproj": project,
		}, []string{"Directory.Packages.props", "b/b.csproj"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			advisories := advisoryExport(t, map[string][]string{"crates.io": nil, "NuGet": nil, "SwiftURL": nil})
			_, _, gaps, err := scanDependencies(t, advisories, tc.files)
			testutil.FailErr(t, "scan", err)
			if !slices.Equal(gaps, tc.gaps) {
				t.Errorf("gaps = %v, want %v", gaps, tc.gaps)
			}
		})
	}
}
