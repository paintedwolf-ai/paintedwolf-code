package localdata

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestEveryConfigRootFileIsClassified requires a registry entry for every name
// production code joins onto the config root, whether via literal, constant, or
// typed enginepaths helper.
func TestEveryConfigRootFileIsClassified(t *testing.T) {
	t.Parallel()
	found := configRootEntriesFromSource(t, filepath.Join("..", ".."))
	for site, name := range typedEnginePathConfigRoots(t) {
		if !slices.Contains(found[name], site) {
			found[name] = append(found[name], site)
		}
	}
	if len(found) == 0 {
		t.Fatal("scan found no config-root files — the anchor stopped matching, so this guard is inert")
	}

	names := make([]string, 0, len(found))
	for name := range found {
		names = append(names, name)
	}
	sort.Strings(names)

	classified := make(map[string]ConfigRootEntry)
	for _, e := range configRootRegistry {
		classified[e.Name] = e
	}

	for _, name := range names {
		if _, ok := classified[name]; !ok {
			t.Errorf("config-root entry %q (written in %s) is missing from configRootRegistry",
				name, strings.Join(found[name], ", "))
		}
	}
}

func TestConfigRootRegistryIntegrity(t *testing.T) {
	t.Parallel()
	entries := configRootRegistry
	if len(entries) == 0 {
		t.Fatal("configRootRegistry is empty")
	}

	seen := make(map[string]bool)
	for _, e := range entries {
		if strings.TrimSpace(e.Name) == "" {
			t.Fatal("configRootRegistry contains an entry with an empty name")
		}
		if strings.Contains(e.Name, "/") || strings.Contains(e.Name, "\\") {
			t.Errorf("entry %q contains path separators; configRootRegistry must only classify top-level entries", e.Name)
		}
		if seen[e.Name] {
			t.Errorf("entry %q is registered more than once in configRootRegistry", e.Name)
		}
		seen[e.Name] = true

		if strings.TrimSpace(e.Reason) == "" {
			t.Errorf("entry %q has an empty Reason; every entry must declare its rationale", e.Name)
		}

		if e.Class == "" {
			t.Errorf("entry %q has an empty Class", e.Name)
		}

		// Secrets are excluded from backup and diagnostics.
		if e.IsSecret {
			if e.IncludeInBackup {
				t.Errorf("secret entry %q must NOT have IncludeInBackup=true", e.Name)
			}
			if e.IncludeInDiagnostics {
				t.Errorf("secret entry %q must NOT have IncludeInDiagnostics=true", e.Name)
			}
		}

		// Archive-excluded entries are omitted from backup.
		if e.Class == ClassArchiveExcluded && e.IncludeInBackup {
			t.Errorf("archive-excluded entry %q must NOT have IncludeInBackup=true", e.Name)
		}

		if e.Class == ClassLocalDataBucket && e.IncludeInBackup {
			t.Errorf("local data bucket %q must not have IncludeInBackup=true", e.Name)
		}

		lookedUp, ok := LookupConfigRootEntry(e.Name)
		if !ok || lookedUp.Name != e.Name || lookedUp.Class != e.Class {
			t.Errorf("LookupConfigRootEntry(%q) failed or returned mismatched entry", e.Name)
		}
	}
}

// TestDBWipeMatchesStoreCoupled runs scripts/db-wipe.sh against an isolated
// temporary store and verifies it removes every store-coupled file and
// directory, preserves non-store-coupled entries, and refuses to wipe while a
// process holds store.db open.
func TestDBWipeMatchesStoreCoupled(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("scripts/db-wipe.sh requires bash and lsof")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skipf("bash unavailable: %v", err)
	}
	if _, err := exec.LookPath("lsof"); err != nil {
		t.Skipf("lsof unavailable: %v", err)
	}

	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "..", "scripts", "db-wipe.sh"))
	testutil.FailErr(t, "resolve scripts/db-wipe.sh", err)

	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, storeFileName)

	for _, rel := range storeCoupledRelPaths {
		p := filepath.Join(dataDir, rel)
		testutil.FailErr(t, "seed store-coupled file "+rel, os.WriteFile(p, []byte("coupled:"+rel), 0o600))
	}
	for _, rel := range storeCoupledRelDirs {
		p := filepath.Join(dataDir, rel, "sentinel.txt")
		testutil.FailErr(t, "mkdir store-coupled dir "+rel, os.MkdirAll(filepath.Dir(p), 0o700))
		testutil.FailErr(t, "seed store-coupled dir "+rel, os.WriteFile(p, []byte("coupled:"+rel), 0o600))
	}

	type retainedControl struct {
		rel   string
		isDir bool
	}
	var retained []retainedControl
	for _, entry := range configRootRegistry {
		if entry.StoreCoupled {
			continue
		}
		retained = append(retained, retainedControl{rel: entry.Name, isDir: entry.IsDir})
		if entry.IsDir {
			p := filepath.Join(dataDir, entry.Name, "keep.txt")
			testutil.FailErr(t, "mkdir retained dir "+entry.Name, os.MkdirAll(filepath.Dir(p), 0o700))
			testutil.FailErr(t, "seed retained dir "+entry.Name, os.WriteFile(p, []byte("keep:"+entry.Name), 0o600))
		} else {
			p := filepath.Join(dataDir, entry.Name)
			testutil.FailErr(t, "seed retained file "+entry.Name, os.WriteFile(p, []byte("keep:"+entry.Name), 0o600))
		}
	}

	runWipe := func() ([]byte, error) {
		cmd := exec.CommandContext(t.Context(), "bash", scriptPath)
		cmd.Env = append(os.Environ(), "LYCAON_DB_PATH="+dbPath)
		return cmd.CombinedOutput()
	}

	// Open-holder guard: holding store.db open must refuse the wipe and leave every path untouched.
	holder, err := os.Open(dbPath)
	testutil.FailErr(t, "open store.db holder", err)
	out, err := runWipe()
	testutil.FailErr(t, "close store.db holder", holder.Close())
	if err == nil {
		t.Fatalf("db-wipe.sh succeeded while store.db was open:\n%s", out)
	}
	for _, rel := range storeCoupledRelPaths {
		if _, statErr := os.Stat(filepath.Join(dataDir, rel)); statErr != nil {
			t.Fatalf("store-coupled file %q disappeared despite open-holder refusal: %v", rel, statErr)
		}
	}
	for _, rel := range storeCoupledRelDirs {
		if _, statErr := os.Stat(filepath.Join(dataDir, rel, "sentinel.txt")); statErr != nil {
			t.Fatalf("store-coupled dir %q disappeared despite open-holder refusal: %v", rel, statErr)
		}
	}

	// With no holder, db-wipe.sh removes every store-coupled file and directory and preserves controls.
	out, err = runWipe()
	if err != nil {
		t.Fatalf("db-wipe.sh failed after holder closed: %v\n%s", err, out)
	}
	for _, rel := range storeCoupledRelPaths {
		if _, statErr := os.Stat(filepath.Join(dataDir, rel)); !os.IsNotExist(statErr) {
			t.Errorf("store-coupled file %q survived db-wipe.sh (stat err=%v)", rel, statErr)
		}
	}
	for _, rel := range storeCoupledRelDirs {
		if _, statErr := os.Stat(filepath.Join(dataDir, rel)); !os.IsNotExist(statErr) {
			t.Errorf("store-coupled dir %q survived db-wipe.sh (stat err=%v)", rel, statErr)
		}
	}
	for _, ctrl := range retained {
		target := filepath.Join(dataDir, ctrl.rel)
		if ctrl.isDir {
			target = filepath.Join(target, "keep.txt")
		}
		got, readErr := os.ReadFile(target)
		if readErr != nil || string(got) != "keep:"+ctrl.rel {
			t.Errorf("retained control %q damaged by db-wipe.sh: content=%q err=%v", ctrl.rel, got, readErr)
		}
	}
}

func TestSecretCanaryExclusion(t *testing.T) {
	t.Parallel()

	backupPaths := BackupRelPaths()
	backupDirs := BackupRelDirs()

	for _, e := range configRootRegistry {
		if e.IsSecret || e.Class == ClassArchiveExcluded {
			if slices.Contains(backupPaths, e.Name) {
				t.Errorf("secret entry %q found in BackupRelPaths()", e.Name)
			}
			if slices.Contains(backupDirs, e.Name) {
				t.Errorf("secret entry %q found in BackupRelDirs()", e.Name)
			}
		}
		if e.IsSecret && IsDiagnosticsAllowed(e.Name) {
			t.Errorf("secret entry %q is allowed in diagnostics", e.Name)
		}
	}

	if IsDiagnosticsAllowed("unknown_secret.txt") {
		t.Error("unclassified file unknown_secret.txt is allowed in diagnostics")
	}
	if IsDiagnosticsAllowed("arbitrary.yaml") {
		t.Error("unclassified yaml file arbitrary.yaml is allowed in diagnostics")
	}
}

func TestActiveManagedSecretWritesRemainVaultOnlyWhileLegacyFilesStayExcluded(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"credential-vault.age", ".credential-vault-development-identity", "api.token", "host-identity.pem", "mcp.yaml"} {
		entry, ok := LookupConfigRootEntry(name)
		if !ok {
			t.Fatalf("missing configRootRegistry entry for %q", name)
		}
		if entry.Class != ClassArchiveExcluded || !entry.IsSecret {
			t.Fatalf("%q classification = (%q, IsSecret=%v), want (%q, true)", name, entry.Class, entry.IsSecret, ClassArchiveExcluded)
		}
		if entry.IncludeInBackup || entry.IncludeInDiagnostics || IsDiagnosticsAllowed(name) || IsCredentialRel(name) != true {
			t.Fatalf("%q must remain excluded from backup and diagnostics and classified as a credential path", name)
		}
	}
	for _, legacy := range []string{"api.token", "host-identity.pem", "mcp.yaml"} {
		entry, _ := LookupConfigRootEntry(legacy)
		if !strings.Contains(entry.Reason, "credential-vault.age") {
			t.Fatalf("%q reason %q does not document migration/storage in credential-vault.age", legacy, entry.Reason)
		}
	}
	daemonEntry, ok := LookupConfigRootEntry("daemon.json")
	if !ok || daemonEntry.Class != ClassArchiveExcluded || daemonEntry.IsSecret || daemonEntry.IncludeInBackup || daemonEntry.IncludeInDiagnostics {
		t.Fatalf("daemon.json entry = %+v, want non-secret archive-excluded supervisor metadata", daemonEntry)
	}
}

func TestLocalDataBucketsMatchRegistry(t *testing.T) {
	t.Parallel()
	claimed := map[string]bool{}
	for _, e := range configRootRegistry {
		if e.Bucket != "" && !Known(e.Bucket) {
			t.Errorf("entry %q names unknown bucket %q", e.Name, e.Bucket)
		}
		if e.Class == ClassLocalDataBucket && e.Bucket == "" {
			t.Errorf("local data entry %q names no bucket", e.Name)
		}
		claimed[e.Bucket] = true
	}
	for _, id := range Catalog() {
		if !claimed[id] {
			t.Errorf("bucket %q owns no registry entry", id)
		}
	}
}

func typedEnginePathConfigRoots(t *testing.T) map[string]string {
	t.Helper()
	probe := filepath.Join(t.TempDir(), "state")
	entries := []struct {
		site string
		path string
	}{
		{"enginepaths.SSHRootUnder", enginepaths.SSHRootUnder(probe)},
		{"enginepaths.DraftsRootUnder", enginepaths.DraftsRootUnder(probe)},
		{"enginepaths.BrowserCacheRootUnder", enginepaths.BrowserCacheRootUnder(probe)},
		{"enginepaths.DecideModelsRootUnder", enginepaths.DecideModelsRootUnder(probe)},
		{"enginepaths.DecideCacheRootUnder", enginepaths.DecideCacheRootUnder(probe)},
		{"enginepaths.ModelfeedRootUnder", enginepaths.ModelfeedRootUnder(probe)},
		{"enginepaths.FetchCacheRootUnder", enginepaths.FetchCacheRootUnder(probe)},
		{"enginepaths.RepoOrientationRootUnder", enginepaths.RepoOrientationRootUnder(probe)},
		{"enginepaths.SourceCatalogCacheRootUnder", enginepaths.SourceCatalogCacheRootUnder(probe)},
		{"enginepaths.OpengrepRuntimeRootUnder", enginepaths.OpengrepRuntimeRootUnder(probe)},
		{"enginepaths.PricingCacheRootUnder", enginepaths.PricingCacheRootUnder(probe)},
		{"enginepaths.ExtensionsCacheRootUnder", enginepaths.ExtensionsCacheRootUnder(probe)},
		{"enginepaths.ExtensionsMetaRootUnder", enginepaths.ExtensionsMetaRootUnder(probe)},
		{"enginepaths.VerifyDetectPathUnder", enginepaths.VerifyDetectPathUnder(probe)},
		{"enginepaths.SessionWorktreesRootUnder", enginepaths.SessionWorktreesRootUnder(probe)},
		{"enginepaths.SessionCheckpointsRootUnder", enginepaths.SessionCheckpointsRootUnder(probe)},
		{"enginepaths.ActionWorkRootUnder", enginepaths.ActionWorkRootUnder(probe)},
		{"enginepaths.ScratchRootUnder", enginepaths.ScratchRootUnder(probe)},
		{"enginepaths.SessionOutputRootUnder", enginepaths.SessionOutputRootUnder(probe)},
		{"enginepaths.WorkerBranchesRootUnder", enginepaths.WorkerBranchesRootUnder(probe)},
		{"enginepaths.WorkerRecoveryRootUnder", enginepaths.WorkerRecoveryRootUnder(probe)},
		{"enginepaths.SourceContentDirName", filepath.Join(probe, enginepaths.SourceContentDirName)},
		{"enginepaths.WorkerBaselinesDirName", filepath.Join(probe, enginepaths.WorkerBaselinesDirName)},
		{"enginepaths.SessionDatabaseDirName", filepath.Join(probe, enginepaths.SessionDatabaseDirName)},
		{"enginepaths.SourceObservationsDBName", filepath.Join(probe, enginepaths.SourceObservationsDBName)},
		{"enginepaths.WorkerPlacementsFileName", filepath.Join(probe, enginepaths.WorkerPlacementsFileName)},
	}
	out := make(map[string]string, len(entries))
	for _, item := range entries {
		rel, err := filepath.Rel(probe, filepath.Clean(item.path))
		if err != nil || rel == "" || rel == "." || strings.HasPrefix(rel, "..") {
			t.Errorf("typed config-root helper %s returned unresolved path %q", item.site, item.path)
			continue
		}
		top, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
		if top == "" {
			t.Errorf("typed config-root helper %s resolved to empty top-level segment (%q)", item.site, item.path)
			continue
		}
		out[item.site] = top
	}
	return out
}

// configRootEntriesFromSource maps a top-level filename to the "file:function"
// sites that join it onto a resolved configdir.UserConfigDir root, resolving
// string literals and constants and failing on unresolved dynamic joins.
func configRootEntriesFromSource(t *testing.T, moduleRoot string) map[string][]string {
	t.Helper()
	type parsedFile struct {
		rel  string
		pkg  string
		file *ast.File
	}
	var files []parsedFile
	pkgConsts := map[string]map[string]string{}

	err := filepath.WalkDir(moduleRoot, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); name == "testdata" || name == "node_modules" || name == ".git" {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		parsed, perr := parser.ParseFile(fset, path, nil, 0)
		if perr != nil {
			return nil
		}
		rel, relErr := filepath.Rel(moduleRoot, path)
		if relErr != nil {
			rel = path
		}
		pkg := parsed.Name.Name
		if pkgConsts[pkg] == nil {
			pkgConsts[pkg] = map[string]string{}
		}
		for _, decl := range parsed.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, ident := range vs.Names {
					if i >= len(vs.Values) {
						continue
					}
					if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if unquoted, uerr := strconv.Unquote(lit.Value); uerr == nil {
							pkgConsts[pkg][ident.Name] = unquoted
						}
					}
				}
			}
		}
		files = append(files, parsedFile{rel: filepath.ToSlash(rel), pkg: pkg, file: parsed})
		return nil
	})
	testutil.FailErr(t, "walk module", err)

	found := map[string][]string{}
	for _, pf := range files {
		importNames := map[string]string{}
		for _, imp := range pf.file.Imports {
			importPath, uerr := strconv.Unquote(imp.Path.Value)
			if uerr != nil {
				continue
			}
			base := filepath.Base(importPath)
			local := base
			if imp.Name != nil && imp.Name.Name != "_" && imp.Name.Name != "." {
				local = imp.Name.Name
			}
			importNames[local] = base
		}
		for _, decl := range pf.file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			rootVars := configRootVarNames(fn.Body)
			if len(rootVars) == 0 {
				continue
			}
			site := pf.rel + ":" + fn.Name.Name
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) < 2 {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "Join" {
					return true
				}
				if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "filepath" {
					return true
				}
				first, ok := call.Args[0].(*ast.Ident)
				if !ok || !rootVars[first.Name] {
					return true
				}
				// Parameterized helper whose sole caller passes "web-research-config.yaml".
				if site == "internal/webresearch/config.go:userConfigPath" {
					if id, ok := call.Args[1].(*ast.Ident); ok && id.Name == "name" {
						return true
					}
				}
				name, resolved := resolveConfigRootSegment(call.Args[1], pf.pkg, importNames, pkgConsts)
				if !resolved || name == "" {
					t.Errorf("unresolved config-root filepath.Join argument in %s", site)
					return true
				}
				top, _, _ := strings.Cut(filepath.ToSlash(strings.TrimPrefix(name, "/")), "/")
				if !slices.Contains(found[top], site) {
					found[top] = append(found[top], site)
				}
				return true
			})
		}
	}
	return found
}

// configRootVarNames returns variable names assigned from configdir.UserConfigDir().
func configRootVarNames(body *ast.BlockStmt) map[string]bool {
	vars := map[string]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || len(assign.Rhs) != 1 || len(assign.Lhs) == 0 {
			return true
		}
		call, ok := assign.Rhs[0].(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "UserConfigDir" {
			return true
		}
		if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != "configdir" {
			return true
		}
		if ident, ok := assign.Lhs[0].(*ast.Ident); ok && ident.Name != "_" {
			vars[ident.Name] = true
		}
		return true
	})
	return vars
}

func resolveConfigRootSegment(expr ast.Expr, currentPkg string, importNames map[string]string, pkgConsts map[string]map[string]string) (string, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		val, err := strconv.Unquote(e.Value)
		return val, err == nil
	case *ast.Ident:
		val, ok := pkgConsts[currentPkg][e.Name]
		return val, ok
	case *ast.SelectorExpr:
		pkgIdent, ok := e.X.(*ast.Ident)
		if !ok {
			return "", false
		}
		pkgName := pkgIdent.Name
		if mapped, found := importNames[pkgName]; found {
			pkgName = mapped
		}
		val, ok := pkgConsts[pkgName][e.Sel.Name]
		return val, ok
	default:
		return "", false
	}
}

// Editor outbox data survives backup and store reset through the shared layout.
func TestNativeEditorOutboxBelongsToDurableInstallation(t *testing.T) {
	t.Parallel()
	var format struct {
		Directory string `json:"directory"`
		Lock      string `json:"lock"`
	}
	raw, err := os.ReadFile(filepath.Join("..", "editoroutbox", "format.json"))
	testutil.FailErr(t, "read native editor layout", err)
	testutil.FailErr(t, "decode native editor layout", json.Unmarshal(raw, &format))
	if format.Directory == "" || !slices.Contains(BackupRelDirs(), format.Directory) || !slices.Contains(StoreResetRecoveryRelDirs(), format.Directory) {
		t.Fatal("native editor work is outside durable backup or reset recovery")
	}
	if strings.HasPrefix(format.Lock, format.Directory+"/") {
		t.Fatal("capture lock moves with replaced editor data")
	}
	native, err := os.ReadFile(filepath.Join("..", "..", "..", "lycaon-den", "src-tauri", "src", "app_state", "document_outbox.rs"))
	testutil.FailErr(t, "read native editor owner", err)
	if !strings.Contains(strings.Join(strings.Fields(string(native)), ""), `include_str!("../../../../lycaon/internal/editoroutbox/format.json")`) {
		t.Fatal("native editor owner does not use the shared durable layout")
	}
}
