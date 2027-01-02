package library

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/google/osv-scalibr/extractor"
	"github.com/google/osv-scalibr/extractor/filesystem"
	"github.com/google/osv-scalibr/extractor/filesystem/language/dart/packageconfig"
	"github.com/google/osv-scalibr/extractor/filesystem/language/dart/pubspec"
	"github.com/google/osv-scalibr/extractor/filesystem/language/dotnet/csproj"
	"github.com/google/osv-scalibr/extractor/filesystem/language/dotnet/depsjson"
	"github.com/google/osv-scalibr/extractor/filesystem/language/dotnet/packagesconfig"
	"github.com/google/osv-scalibr/extractor/filesystem/language/dotnet/packageslockjson"
	"github.com/google/osv-scalibr/extractor/filesystem/language/dotnet/projectassetsjson"
	"github.com/google/osv-scalibr/extractor/filesystem/language/elixir/mixlock"
	"github.com/google/osv-scalibr/extractor/filesystem/language/java/gradlelockfile"
	"github.com/google/osv-scalibr/extractor/filesystem/language/javascript/pnpmlock"
	"github.com/google/osv-scalibr/extractor/filesystem/language/javascript/yarnlock"
	"github.com/google/osv-scalibr/extractor/filesystem/language/php/composerlock"
	"github.com/google/osv-scalibr/extractor/filesystem/language/python/pipfilelock"
	"github.com/google/osv-scalibr/extractor/filesystem/language/ruby/gemfilelock"
	"github.com/google/osv-scalibr/extractor/filesystem/language/ruby/gemspec"
	"github.com/google/osv-scalibr/extractor/filesystem/language/rust/cargolock"
	"github.com/google/osv-scalibr/extractor/filesystem/language/rust/cargotoml"
	"github.com/google/osv-scalibr/extractor/filesystem/language/swift/packageresolved"
	"github.com/google/osv-scalibr/inventory"
	"gopkg.in/yaml.v3"
)

// lockedLanguage is a language that the scan reads from its lock files, beside
// the languages the library reads by default.
type lockedLanguage struct {
	// locks are the readers of files that hold the resolved versions.
	locks []string
	// manifests are the readers of files whose dependencies such a lock file
	// resolves, in the folder of the lock file and below it.
	manifests []string
}

var lockedLanguages = []lockedLanguage{
	{locks: []string{cargolock.Name}, manifests: []string{cargotoml.Name}},
	{locks: []string{gemfilelock.Name}, manifests: []string{gemspec.Name}},
	{locks: []string{composerlock.Name}},
	{
		locks:     []string{packageslockjson.Name, packagesconfig.Name, depsjson.Name, projectassetsjson.Name},
		manifests: []string{csproj.Name},
	},
	{locks: []string{pubspec.Name}, manifests: []string{packageconfig.Name}},
	{locks: []string{mixlock.Name}},
	{locks: []string{packageresolved.Name}},
}

func (l lockedLanguage) lockReaders() []string     { return l.locks }
func (l lockedLanguage) manifestReaders() []string { return l.manifests }

func isDotnetProject(file dependencyFile) bool { return file.reader == csproj.Name }

// dependencyReaders names the library's readers that a dependency scan uses.
func dependencyReaders() []string {
	names := []string{"default"}
	for _, language := range lockedLanguages {
		names = append(names, language.locks...)
	}
	return names
}

// accountingReader reports each file that the library's reader lost: some
// readers skip what they cannot parse and call the file read, and some panic.
type accountingReader struct{ filesystem.Extractor }

func (r accountingReader) Extract(ctx context.Context, input *filesystem.ScanInput) (found inventory.Inventory, err error) {
	defer func() {
		if cause := recover(); cause != nil {
			found, err = inventory.Inventory{}, fmt.Errorf("the reader stopped: %v", cause)
		}
	}()
	check := lossChecks[r.Name()]
	if check == nil {
		return r.Extractor.Extract(ctx, input)
	}
	content, err := io.ReadAll(input.Reader)
	if err != nil {
		return inventory.Inventory{}, err
	}
	whole := *input
	whole.Reader = bytes.NewReader(content)
	if found, err = r.Extractor.Extract(ctx, &whole); err != nil {
		return found, err
	}
	return found, check(content, found.Packages)
}

// lossChecks find what the lenient readers pass over.
var lossChecks = map[string]func(content []byte, found []*extractor.Package) error{
	gemfilelock.Name:       checkGemfileLock,
	mixlock.Name:           checkMixLock,
	depsjson.Name:          checkDepsJSON,
	packageslockjson.Name:  checkJSONObject,
	projectassetsjson.Name: checkJSONObject,
	packageresolved.Name:   checkJSONObject,
	pipfilelock.Name:       checkJSONObject,
	pnpmlock.Name:          checkYAMLMap,
	yarnlock.Name:          checkLines(yarnLine),
	gradlelockfile.Name:    checkLines(gradleLine),
}

var (
	gemfileSection = regexp.MustCompile(`^[A-Z]+( [A-Z]+)*$`)
	mixEntry       = regexp.MustCompile(`^\s+"[^"]+": *\{`)
	// yarnLine is a comment, the heading of an entry, or a line of an entry.
	yarnLine = regexp.MustCompile(`^(\s.*|#.*|.*:)?$`)
	// gradleLine is a comment, one module with its configurations, or the
	// configurations without modules.
	gradleLine = regexp.MustCompile(`^\s*(#.*|[^:=]+:[^:=]+:[^=]+=.*|empty=.*)?$`)
)

// checkGemfileLock accepts only lines under a section heading. Conflict markers
// and other text end a section for the library, which then drops its gems.
func checkGemfileLock(content []byte, _ []*extractor.Package) error {
	sections := 0
	for line := range strings.Lines(string(content)) {
		line = strings.TrimRight(line, "\r\n")
		if line == "" || strings.HasPrefix(line, " ") {
			continue
		}
		if !gemfileSection.MatchString(line) {
			return errors.New("a line outside every section")
		}
		sections++
	}
	if sections == 0 {
		return errors.New("no section")
	}
	return nil
}

// checkMixLock accepts one whole map whose entries were all read.
func checkMixLock(content []byte, found []*extractor.Package) error {
	text := strings.TrimSpace(string(content))
	if !strings.HasPrefix(text, "%{") || !strings.HasSuffix(text, "}") {
		return errors.New("not a whole Elixir map")
	}
	entries := 0
	for line := range strings.Lines(text) {
		if mixEntry.MatchString(line) {
			entries++
		}
	}
	if entries != len(found) {
		return fmt.Errorf("%d of %d entries could be read", len(found), entries)
	}
	return nil
}

// checkDepsJSON refuses broken JSON. Other tools use the name for valid JSON of
// another shape, which names no .NET package.
func checkDepsJSON(content []byte, _ []*extractor.Package) error {
	var value any
	return json.Unmarshal(content, &value)
}

func checkJSONObject(content []byte, _ []*extractor.Package) error {
	var object map[string]any
	if err := json.Unmarshal(content, &object); err != nil {
		return err
	}
	if object == nil {
		return errors.New("not a JSON object")
	}
	return nil
}

func checkYAMLMap(content []byte, _ []*extractor.Package) error {
	var document yaml.Node
	if err := yaml.Unmarshal(content, &document); err != nil {
		return err
	}
	if len(document.Content) != 1 || document.Content[0].Kind != yaml.MappingNode {
		return errors.New("not a YAML map")
	}
	return nil
}

// checkLines accepts a file whose every line has the form of its format.
func checkLines(form *regexp.Regexp) func([]byte, []*extractor.Package) error {
	return func(content []byte, _ []*extractor.Package) error {
		number := 0
		for line := range strings.Lines(string(content)) {
			number++
			if !form.MatchString(strings.TrimRight(line, "\r\n")) {
				return fmt.Errorf("line %d is not part of a lock file", number)
			}
		}
		return nil
	}
}

// languageOf returns the index of the language whose list holds the reader, or -1.
func languageOf(reader string, list func(lockedLanguage) []string) int {
	return slices.IndexFunc(lockedLanguages, func(language lockedLanguage) bool { return slices.Contains(list(language), reader) })
}
