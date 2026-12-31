package detectionpack

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const npmPublicRegistry = "https://registry.npmjs.org/"

// npmValueOptions are the publish options that take the next word as their value.
var npmValueOptions = map[string]struct{}{
	"--registry": {}, "--tag": {}, "--access": {}, "--otp": {}, "--loglevel": {}, "--provenance-file": {},
}

// npmFlags are the publish options without a value, beside every --no- form.
var npmFlags = map[string]struct{}{
	"--dry-run": {}, "--json": {}, "--provenance": {}, "--force": {}, "-f": {}, "--ignore-scripts": {}, "--silent": {}, "-s": {},
	"--quiet": {}, "-q": {}, "--verbose": {}, "-d": {}, "--yes": {}, "-y": {}, "--report-summary": {}, "--tolerate-republish": {},
}

// npmRedirectOptions select a package or configuration this resolver does not follow.
var npmRedirectOptions = map[string]struct{}{
	"--workspace": {}, "-w": {}, "--workspaces": {}, "-ws": {}, "--prefix": {}, "-C": {}, "--cwd": {}, "--dir": {},
	"--userconfig": {}, "--globalconfig": {}, "--filter": {}, "-F": {}, "--recursive": {}, "-r": {},
	"--include-workspace-root": {},
}

type npmPackage struct {
	Name          string          `json:"name"`
	PublishConfig map[string]any  `json:"publishConfig"`
	Workspaces    json.RawMessage `json:"workspaces"`
}

// publishRegistry returns a registry the package itself names for publishing.
func (p npmPackage) publishRegistry(key string) string {
	value, _ := p.PublishConfig[key].(string)
	return strings.TrimSpace(value)
}

// resolveNpmPublishReach classifies the registry a publish or unpublish uses.
// It is local only when every registry the client may choose is.
func resolveNpmPublishReach(tool, cmd string, args map[string]any, projectDir string, roots []string) (string, bool) {
	// publish and unpublish share the same registry destination model.
	if !commandHasToken(cmd, "publish") && !commandHasToken(cmd, "unpublish") {
		return "", false
	}
	stages := resolveStages(cmd)
	if len(stages) != 1 {
		return EffectReachUnproven, true
	}
	image, argv := stages[0].image, stages[0].argv
	verb := publishVerb(argv)
	if verb < 1 || slices.ContainsFunc(argv, isNpmRedirectOption) {
		return EffectReachUnproven, true
	}
	for _, word := range argv[1:verb] {
		// `yarn npm publish` is a publish; `npm run publish` runs a script.
		if !strings.HasPrefix(word, "-") && word != "npm" {
			return EffectReachUnproven, true
		}
	}
	env, envKnown := commandEnvironment(cmd, args)
	state := stateBeforeProgram(tool, args, projectDir, func(stage resolvedStage) bool {
		return stage.image == image && publishVerb(stage.argv) > 0
	})
	files := npmFiles{roots: authorizedConfigRoots(projectDir, roots), projectDir: projectDir}
	operands, known := npmOperands(argv[verb+1:])
	pkg, ok := publishedPackage(files, argv[verb], operands, state)
	if !known || !ok {
		return EffectReachUnproven, true
	}
	setting := func(key string) []string {
		if values := flagValues(argv, "--"+key); len(values) > 0 {
			return values
		}
		if image != "npm" || !envKnown || !state.envKnown || !state.dirKnown || !state.onlyNavigates {
			return []string{""}
		}
		var matches []string
		for name, value := range env {
			if strings.EqualFold(name, "npm_config_"+key) && value != "" {
				matches = append(matches, value)
			}
		}
		if len(matches) > 0 {
			return matches
		}
		return files.projectSettings(state.dir, key)
	}
	return destinationsReach(npmPublishDestinations(pkg, len(flagValues(argv, "--registry")) > 0, setting), roots), true
}

// npmPublishDestinations lists the registries a client may choose. An empty one
// stands for a choice that is not visible.
func npmPublishDestinations(pkg npmPackage, registryOption bool, setting func(string) []string) []string {
	own := pkg.publishRegistry("registry")
	if scope, _, scoped := strings.Cut(pkg.Name, "/"); scoped && strings.HasPrefix(scope, "@") {
		// A scope's registry comes before the general one, even one given as an option.
		key := scope + ":registry"
		destinations := []string{pkg.publishRegistry(key)}
		if destinations[0] == "" {
			destinations = setting(key)
		}
		if own != "" {
			destinations = append(destinations, own)
		}
		return destinations
	}
	if own != "" && !registryOption {
		return []string{own}
	}
	destinations := setting("registry")
	if own != "" {
		// Older clients let the package's own registry replace the option.
		destinations = append(slices.Clone(destinations), own)
	}
	return slices.Clone(destinations)
}

func publishVerb(argv []string) int {
	return slices.IndexFunc(argv, func(token string) bool { return token == "publish" || token == "unpublish" })
}

func isNpmRedirectOption(token string) bool {
	name, _, _ := strings.Cut(token, "=")
	_, ok := npmRedirectOptions[name]
	return ok
}

// npmOperands returns the operands. known is false when a word after an option
// that is not listed here may be its value or an operand.
func npmOperands(tokens []string) (out []string, known bool) {
	known = true
	for i := 0; i < len(tokens); i++ {
		if !strings.HasPrefix(tokens[i], "-") {
			out = append(out, tokens[i])
			continue
		}
		if _, takesValue := npmValueOptions[tokens[i]]; takesValue || (strings.HasPrefix(tokens[i], "--@") && !strings.Contains(tokens[i], "=")) {
			i++
			continue
		}
		_, flag := npmFlags[tokens[i]]
		if !flag && !strings.HasPrefix(tokens[i], "--no-") && !strings.Contains(tokens[i], "=") && i+1 < len(tokens) && !strings.HasPrefix(tokens[i+1], "-") {
			known = false
		}
	}
	return out, known
}

// publishedPackage returns the name and publishing settings of the package a
// command acts on. ok is false when they cannot be read.
func publishedPackage(files npmFiles, verb string, operands []string, state stateBefore) (npmPackage, bool) {
	if len(operands) > 1 || !state.dirKnown {
		return npmPackage{}, false
	}
	if len(operands) == 0 {
		pkg, found, readable := files.manifest(state.dir)
		return pkg, found || readable
	}
	if verb == "publish" {
		dir, ok := resolveTargetPath(operands[0], state.dir)
		if !ok {
			return npmPackage{}, false
		}
		pkg, found, _ := files.manifest(dir)
		return pkg, found
	}
	name := operands[0]
	if at := strings.LastIndex(name, "@"); at > 0 {
		name = name[:at]
	}
	pkg, _, readable := files.manifest(state.dir)
	if !readable {
		return npmPackage{}, false
	}
	if pkg.Name == name {
		return pkg, true
	}
	return npmPackage{Name: name}, true
}

// npmFiles reads package and client configuration inside the authorized roots.
type npmFiles struct {
	roots      []string
	projectDir string
}

// manifest reads a folder's package.json. readable is true when the folder is
// known to have none, or it was read whole.
func (f npmFiles) manifest(dir string) (pkg npmPackage, found, readable bool) {
	path := filepath.Join(dir, "package.json")
	if !pathUnderRoots(path, f.roots) {
		return npmPackage{}, false, false
	}
	data, ok := readBoundedRegularUnderRoots(path, f.roots, maxRegistryConfigBytes)
	if !ok {
		_, err := os.Lstat(path)
		return npmPackage{}, false, errors.Is(err, os.ErrNotExist)
	}
	if json.Unmarshal(data, &pkg) != nil {
		return npmPackage{}, false, false
	}
	return pkg, true, true
}

// projectSettings returns a setting from each project configuration npm may use
// for a command run in dir: the nearest package's, and a workspace root's.
func (f npmFiles) projectSettings(dir, key string) []string {
	var out []string
	nearest := false
	for _, ancestor := range ancestorDirsThrough(dir, f.projectDir, f.roots) {
		pkg, found, readable := f.manifest(ancestor)
		if !readable {
			return []string{""}
		}
		if !found || (nearest && len(pkg.Workspaces) == 0) {
			continue
		}
		nearest = true
		value := f.setting(ancestor, key)
		if value == "" && key == "registry" {
			value = npmPublicRegistry
		}
		out = append(out, value)
	}
	if !nearest {
		if key == "registry" {
			return []string{npmPublicRegistry}
		}
		return []string{""}
	}
	return out
}

func (f npmFiles) setting(dir, key string) string {
	data, ok := readBoundedRegularUnderRoots(filepath.Join(dir, ".npmrc"), f.roots, maxRegistryConfigBytes)
	if !ok {
		return ""
	}
	value := ""
	for line := range strings.Lines(string(data)) {
		name, setting, ok := strings.Cut(line, "=")
		if ok && strings.Trim(strings.TrimSpace(name), `"'`) == key {
			value = strings.Trim(strings.TrimSpace(setting), `"'`)
		}
	}
	return value
}
