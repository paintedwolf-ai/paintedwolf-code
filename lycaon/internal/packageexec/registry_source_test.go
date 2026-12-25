package packageexec

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

const privateRegistry = "https://packages.example.test/"

// registryService answers every lookup with "not found" and records it.
func registryService(t *testing.T) (*Service, *[]string) {
	t.Helper()
	cat, err := loadCatalog()
	testutil.FailErr(t, "load package execution catalog", err)
	var asked []string
	return &Service{catalog: cat, home: t.TempDir(), now: time.Now, client: &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			asked = append(asked, req.URL.String())
			return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Header: make(http.Header)}, nil
		}),
	}}, &asked
}

func writeSettings(t *testing.T, path, content string) {
	t.Helper()
	testutil.FailErr(t, "create settings folder", os.MkdirAll(filepath.Dir(path), 0o700))
	testutil.FailErr(t, "write settings", os.WriteFile(path, []byte(content), 0o600))
}

// privateSettings names privateRegistry as the default in each reader's form.
var privateSettings = map[string]string{
	"npmrc":   "registry=" + privateRegistry + "\n//packages.example.test/:_authToken=secret\n",
	"yarnrc":  "npmRegistryServer: " + privateRegistry + "\n",
	"bunfig":  "[install]\nregistry = \"" + privateRegistry + "\"\n",
	"pip":     "[global]\nindex-url = " + privateRegistry + "\n",
	"maven":   "<settings><mirrors><mirror><url>" + privateRegistry + "</url><mirrorOf>central</mirrorOf></mirror></mirrors></settings>",
	"nuget":   `<configuration><packageSources><add key="own" value="` + privateRegistry + `" /></packageSources></configuration>`,
	"bundler": "---\nBUNDLE_MIRROR__ALL: \"" + privateRegistry + "\"\n",
	"none":    "anything",
}

func TestEveryRegistryFileSettlesOrRefusesEveryCommand(t *testing.T) {
	cat, err := loadCatalog()
	testutil.FailErr(t, "load package execution catalog", err)
	for _, commands := range cat.byExecutable {
		for _, command := range commands {
			m, rule := command.manager, command.rule
			for _, file := range m.RegistryFiles {
				if len(file.Executables) > 0 && !slices.Contains(file.Executables, rule.Executable) {
					continue
				}
				name := strings.Join(append([]string{m.ID, file.Path, rule.Executable}, rule.Verbs...), " ")
				t.Run(name, func(t *testing.T) {
					home, project, machine := t.TempDir(), t.TempDir(), t.TempDir()
					path := filepath.Join(project, file.Path)
					if filepath.IsAbs(file.Path) {
						path = filepath.Join(machine, file.Path)
					}
					if rest, ok := strings.CutPrefix(file.Path, "~/"); ok {
						path = filepath.Join(home, rest)
					}
					settle := func(match classified) (map[string]string, *RegistryRefusal) {
						settings, refusal := readRegistrySettings(m, rule, registryPlaces{home: home, folder: filepath.Join(project, "sub"), project: project, machine: machine})
						if refusal != nil {
							return nil, refusal
						}
						registries, _, refusal := match.settleRegistries(settings)
						return registries, refusal
					}
					plain := classified{manager: m, rule: rule, packages: []string{"demo"}}
					if registries, refusal := settle(plain); refusal != nil || registries["demo"] != "" {
						t.Fatalf("without the file: registries %v, refusal %+v", registries, refusal)
					}
					writeSettings(t, path, privateSettings[file.Reader])
					_, refusal := settle(plain)
					if refusal == nil || refusal.File != file.Path {
						t.Fatalf("refusal = %+v, want one naming %s", refusal, file.Path)
					}
					if known := file.Reader != "none"; known != (refusal.Address == privateRegistry) {
						t.Fatalf("refusal address = %q with reader %s", refusal.Address, file.Reader)
					}
					flag := rule.registryFlag(false)
					if file.Reader != "none" && refusal.Flag != flag {
						t.Fatalf("refusal offers %q, want %q", refusal.Flag, flag)
					}
					if flag == "" {
						return
					}
					args := append(slices.Clone(rule.Verbs), flag, privateRegistry)
					if len(rule.PackageFlags) > 0 {
						args = append(args, rule.PackageFlags[0], "demo")
					} else {
						args = append(args, "demo")
					}
					named, ok := classifyRule(compiledRule{manager: m, rule: rule}, args)
					if !ok {
						t.Fatalf("%v is not recognized", args)
					}
					if registries, refusal := settle(named); refusal != nil || registries["demo"] != privateRegistry {
						t.Fatalf("with the registry named: registries %v, refusal %+v", registries, refusal)
					}
					writeSettings(t, path, "[<{: unread")
					if _, refusal := settle(named); refusal == nil || refusal.Problem == "" || refusal.Flag != "" {
						t.Fatalf("an unreadable file with the registry named: refusal %+v", refusal)
					}
				})
			}
		}
	}
}

// unnamedSettings are settings that name no registry or the public one.
var unnamedSettings = map[string]string{
	"npmrc":   "//registry.npmjs.org/:_authToken=secret\nfund=false\n",
	"yarnrc":  "nodeLinker: node-modules\n",
	"bunfig":  "[install]\nexact = true\n",
	"pip":     "[global]\ntimeout = 60\n",
	"maven":   "<settings xmlns=\"http://maven.apache.org/SETTINGS/1.2.0\"><servers><server><id>own</id><password>secret</password></server></servers></settings>",
	"nuget":   `<configuration><packageSources><add key="nuget.org" value="https://api.nuget.org/v3/index.json" protocolVersion="3" /></packageSources></configuration>`,
	"bundler": "---\nBUNDLE_PATH: \"vendor/bundle\"\nBUNDLE_GEMS__EXAMPLE__TEST: \"user:secret\"\n",
}

func TestSettingsThatNameNoOtherRegistryChangeNothing(t *testing.T) {
	cat, err := loadCatalog()
	testutil.FailErr(t, "load package execution catalog", err)
	for _, commands := range cat.byExecutable {
		for _, command := range commands {
			for _, file := range command.manager.RegistryFiles {
				rest, own := strings.CutPrefix(file.Path, "~/")
				if !own || file.Reader == "none" {
					continue
				}
				home := t.TempDir()
				writeSettings(t, filepath.Join(home, rest), unnamedSettings[file.Reader])
				settings, unreadable := readRegistrySettings(command.manager, command.rule, registryPlaces{home: home, machine: home})
				if unreadable != nil {
					t.Fatalf("%s %s: refusal %+v", command.manager.ID, file.Path, unreadable)
				}
				match := classified{manager: command.manager, rule: command.rule, packages: []string{"demo"}}
				if registries, environment, refusal := match.settleRegistries(settings); refusal != nil || registries["demo"] != "" || len(environment) > 0 {
					t.Errorf("%s %s: registries %v, environment %v, refusal %+v", command.manager.ID, file.Path, registries, environment, refusal)
				}
			}
		}
	}
}

func TestOnlyPublicPackagesAreLookedUp(t *testing.T) {
	const scoped = "@acme:registry=" + privateRegistry + "\n"
	tests := map[string]struct {
		home, project, command string
		reason                 RegistryRefusalReason
		lookup                 bool
		registry               string
	}{
		"no settings":                 {command: "npx demo", lookup: true},
		"public registry in settings": {home: "registry=https://registry.npmjs.org/\n", command: "npx demo", lookup: true},
		"private default":             {home: privateSettings["npmrc"], command: "npx demo", reason: RegistryNotNamed},
		"private default, named":      {home: privateSettings["npmrc"], command: "npx --registry " + privateRegistry + " demo", registry: privateRegistry},
		"sign-in in the command":      {command: "npx --registry https://user:secret@packages.example.test/ demo", registry: privateRegistry},
		"private scope":               {home: scoped, command: "npx @acme/demo", reason: RegistryNotNamed},
		"private scope, named":        {home: scoped, command: "npx --registry " + privateRegistry + " @acme/demo", registry: privateRegistry},
		"private scope, public name":  {home: scoped, command: "npx demo", lookup: true},
		"private scope for bun":       {home: scoped, command: "bunx demo", reason: RegistryUnsupported},
		"project settings":            {project: privateSettings["npmrc"], command: "npx demo", reason: RegistryNotNamed},
		"project against home":        {home: privateSettings["npmrc"], project: "registry=https://registry.npmjs.org/\n", command: "npx demo", reason: RegistryConflict},
		"unread form":                 {home: "registry=${REGISTRY}\n", command: "npx demo", reason: RegistryUnreadable},
		"unread form, named":          {home: "registry=${REGISTRY}\n", command: "npx --registry " + privateRegistry + " demo", reason: RegistryUnreadable},
		"variable":                    {command: "NPM_CONFIG_REGISTRY=" + privateRegistry + " npx demo", reason: RegistryUnread},
		"variable through env":        {command: "env npm_config_registry=" + privateRegistry + " npx demo", reason: RegistryUnread},
		"variable, named":             {command: "env npm_config_registry=https://other.example.test/ npx --registry " + privateRegistry + " demo", registry: privateRegistry},
		"scope variable, named":       {command: "env npm_config_@acme:registry=https://other.example.test/ npx --registry " + privateRegistry + " demo", reason: RegistryUnread},
		"other settings file":         {command: "npx --userconfig other demo", reason: RegistryUnread},
		"folder as source":            {command: "dotnet tool install --add-source ./built demo", registry: "named with --add-source"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			service, asked := registryService(t)
			project := t.TempDir()
			if test.home != "" {
				writeSettings(t, filepath.Join(service.home, ".npmrc"), test.home)
			}
			if test.project != "" {
				writeSettings(t, filepath.Join(project, ".npmrc"), test.project)
			}
			got, err := service.Preflight(t.Context(), map[string]any{"command": test.command}, project, project)
			testutil.FailErr(t, "preflight", err)
			if got == nil {
				t.Fatal("the package run was not recognized")
			}
			if (len(*asked) > 0) != test.lookup {
				t.Errorf("lookups = %v, want any: %v", *asked, test.lookup)
			}
			if test.reason != "" {
				if got.RegistryRefusal == nil || got.RegistryRefusal.Reason != test.reason {
					t.Fatalf("refusal = %+v, want %s", got.RegistryRefusal, test.reason)
				}
				return
			}
			if got.RegistryRefusal != nil {
				t.Fatalf("refused: %+v", got.RegistryRefusal)
			}
			if test.registry != "" && (got.Packages[0].Registry != test.registry || got.Packages[0].Status != api.PackageIdentityPrivateRegistry) {
				t.Errorf("package = %+v, want registry %s without public facts", got.Packages[0], test.registry)
			}
			if test.home == scoped && !slices.Contains(got.Environment, "npm_config_@acme:registry="+privateRegistry) {
				t.Errorf("environment = %v, want the scope's registry", got.Environment)
			}
		})
	}
}

// A shell or env can drop the variable that names a scope's registry, and the
// manager then asks the public one for a scoped name it meets on the way.
func TestEveryWrapperRefusesAPrivateScope(t *testing.T) {
	service, asked := registryService(t)
	writeSettings(t, filepath.Join(service.home, ".npmrc"), "@acme:registry="+privateRegistry+"\n")
	project := t.TempDir()
	for _, w := range service.catalog.wrappers {
		if w.Mode == "module_command" {
			continue // starts Python modules, none of which reads scopes
		}
		t.Run(w.Executable, func(t *testing.T) {
			command := w.Executable + " " + strings.Repeat("60 ", w.Operands) + "npx demo"
			if w.Mode == "shell_command" || w.Mode == "posix_shell_command" {
				command = w.Executable + " " + w.CommandFlags[0] + " 'npx demo'"
			}
			got, err := service.Preflight(t.Context(), map[string]any{"command": command}, project, project)
			testutil.FailErr(t, "preflight", err)
			if got == nil || got.RegistryRefusal == nil || got.RegistryRefusal.Reason != RegistryWrapped {
				t.Fatalf("%s: %+v, want a refusal", command, got)
			}
		})
	}
	if len(*asked) > 0 {
		t.Errorf("names were looked up: %v", *asked)
	}
}

func TestEveryClosedRegistryFileIsDeclared(t *testing.T) {
	sensitive, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load protected paths", err)
	cat, err := loadCatalog()
	testutil.FailErr(t, "load package execution catalog", err)
	testutil.FailErr(t, "shipped declarations", cat.requireRegistryDeclarations(sensitive))
	for _, location := range sensitive.Locations() {
		if location.ID != "registry-credentials" {
			continue
		}
		for _, path := range location.Paths {
			delete(cat.registryPaths, path)
			if err := cat.requireRegistryDeclarations(sensitive); err == nil || !strings.Contains(err.Error(), path) {
				t.Errorf("without %s: error = %v", path, err)
			}
			cat.registryPaths[path] = struct{}{}
		}
	}
}

func TestTheInheritedEnvironmentCounts(t *testing.T) {
	cat, err := loadCatalog()
	testutil.FailErr(t, "load package execution catalog", err)
	for _, commands := range cat.byExecutable {
		for _, command := range commands {
			for _, variable := range slices.Concat(command.manager.RegistryEnvironment, command.manager.SettingsEnvironment) {
				t.Setenv(strings.ToUpper(variable), privateRegistry)
			}
		}
	}
	service, asked := registryService(t)
	service.environment = exec.AgentCommandEnviron
	config := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", config)
	for _, program := range []string{"npx demo", "pip install demo"} {
		got, err := service.Preflight(t.Context(), map[string]any{"command": program}, "", "")
		testutil.FailErr(t, "preflight", err)
		if got.RegistryRefusal != nil || len(*asked) == 0 {
			t.Errorf("%s: a variable that does not reach the program counted: %+v", program, got.RegistryRefusal)
		}
	}
	writeSettings(t, filepath.Join(config, "pip", "pip.conf"), privateSettings["pip"])
	got, err := service.Preflight(t.Context(), map[string]any{"command": "pip install demo"}, "", "")
	testutil.FailErr(t, "preflight with moved settings", err)
	if got.RegistryRefusal == nil || got.RegistryRefusal.Reason != RegistryNotNamed {
		t.Errorf("moved settings: refusal %+v", got.RegistryRefusal)
	}
	service.environment = func() []string { return []string{"NPM_CONFIG_REGISTRY=" + privateRegistry} }
	got, err = service.Preflight(t.Context(), map[string]any{"command": "npx demo"}, "", "")
	testutil.FailErr(t, "preflight with an inherited registry", err)
	if got.RegistryRefusal == nil || got.RegistryRefusal.Reason != RegistryUnread {
		t.Errorf("a variable that reaches the program: refusal %+v", got.RegistryRefusal)
	}
}
