package localdata

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestEveryConfigRootFileIsClassified requires a registry entry for every name
// production code joins onto the config root.
func TestEveryConfigRootFileIsClassified(t *testing.T) {
	t.Parallel()
	found := configRootFileLiterals(t, filepath.Join("..", ".."))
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
		// Joined onto subdirectories of the config root.
		if name == "known_hosts" || name == enginepaths.SourceCatalogDirName || name == "promote.lock" || name == "promote-transactions" {
			continue
		}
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

// TestDBWipeMatchesStoreCoupled requires scripts/db-wipe.sh to remove exactly
// the store-coupled entries.
func TestDBWipeMatchesStoreCoupled(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "scripts", "db-wipe.sh"))
	testutil.FailErr(t, "read scripts/db-wipe.sh", err)
	script := string(data)

	dirLoop := regexp.MustCompile(`for name in ([^;]+);\s*do\s*path="\$\{DATA_DIR\}/\$\{name\}"\s*if \[\[ -e "\$\{path\}" \]\];\s*then\s*rm -rf`).FindStringSubmatch(script)
	if dirLoop == nil {
		t.Fatal("could not find directory wipe loop in scripts/db-wipe.sh")
	}
	wipedDirs := strings.Fields(dirLoop[1])
	sort.Strings(wipedDirs)
	if !slices.Equal(wipedDirs, storeCoupledRelDirs) {
		t.Errorf("scripts/db-wipe.sh wiped directories mismatch:\n  got:  %v\n  want: %v", wipedDirs, storeCoupledRelDirs)
	}

	storeLoop := regexp.MustCompile(`for path in ((?:"\$\{DB_PATH\}[^"]*"\s*)+);`).FindStringSubmatch(script)
	if storeLoop == nil {
		t.Fatal("could not find store wipe loop in scripts/db-wipe.sh")
	}
	var wipedFiles []string
	for _, quoted := range strings.Fields(storeLoop[1]) {
		wipedFiles = append(wipedFiles, storeFileName+strings.TrimPrefix(strings.Trim(quoted, `"`), "${DB_PATH}"))
	}

	dbLoop := regexp.MustCompile(`for name in ([^;]+);\s*do\s*for suffix in ([^;]+);`).FindStringSubmatch(script)
	if dbLoop == nil {
		t.Fatal("could not find secondary database wipe loop in scripts/db-wipe.sh")
	}
	for _, name := range strings.Fields(dbLoop[1]) {
		for _, suffix := range strings.Fields(dbLoop[2]) {
			wipedFiles = append(wipedFiles, name+strings.Trim(suffix, `"`))
		}
	}
	sort.Strings(wipedFiles)
	if !slices.Equal(wipedFiles, storeCoupledRelPaths) {
		t.Errorf("scripts/db-wipe.sh wiped files mismatch:\n  got:  %v\n  want: %v", wipedFiles, storeCoupledRelPaths)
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

// configRootFileLiterals maps a filename to the "file:function" sites that join
// it onto a resolved config root.
func configRootFileLiterals(t *testing.T, moduleRoot string) map[string][]string {
	t.Helper()
	files := parseProductionFiles(t, moduleRoot)
	constants := stringConstants(files)
	found := map[string][]string{}
	for path, file := range files {
		if strings.HasPrefix(path, foreignConfigDirPrefix) {
			continue
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			for _, name := range joinedFilenames(fn.Body, file.Name.Name, resolvesConfigRoot(fn.Body), rootNames(path), constants) {
				site := path + ":" + fn.Name.Name
				if !slices.Contains(found[name], site) {
					found[name] = append(found[name], site)
				}
			}
		}
	}
	return found
}

// foreignConfigDirPrefix reads another program's configuration folder.
const foreignConfigDirPrefix = "internal/session/loopback_holder"

func parseProductionFiles(t *testing.T, moduleRoot string) map[string]*ast.File {
	t.Helper()
	files := map[string]*ast.File{}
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
		parsed, perr := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if perr != nil {
			return nil
		}
		rel, relErr := filepath.Rel(moduleRoot, path)
		if relErr != nil {
			rel = path
		}
		files[filepath.ToSlash(rel)] = parsed
		return nil
	})
	testutil.FailErr(t, "walk module", err)
	return files
}

// stringConstants maps "package.Name" to the value of a literal constant.
func stringConstants(files map[string]*ast.File) map[string]string {
	out := map[string]string{}
	for _, file := range files {
		for _, decl := range file.Decls {
			group, ok := decl.(*ast.GenDecl)
			if !ok || group.Tok != token.CONST {
				continue
			}
			for _, spec := range group.Specs {
				value, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range value.Names {
					if i < len(value.Values) {
						if text, ok := literalText(value.Values[i]); ok {
							out[file.Name.Name+"."+name.Name] = text
						}
					}
				}
			}
		}
	}
	return out
}

func literalText(expr ast.Expr) (string, bool) {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	text, err := strconv.Unquote(lit.Value)
	return text, err == nil
}

// resolvesConfigRoot reports whether body calls configdir.UserConfigDir.
func resolvesConfigRoot(body *ast.BlockStmt) bool {
	anchored := false
	ast.Inspect(body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && calls(call, "configdir", "UserConfigDir") {
			anchored = true
		}
		return true
	})
	return anchored
}

func calls(call *ast.CallExpr, pkg, name string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	ident, ok := sel.X.(*ast.Ident)
	return ok && ident.Name == pkg
}

// rootNames are the names under which the file's package passes the config root
// on. The composition root calls it Directory.
func rootNames(path string) []string {
	names := []string{"configdir", "stateroot", "datadir"}
	if strings.HasPrefix(path, "internal/app/") {
		names = append(names, "directory")
	}
	return names
}

func namesConfigRoot(expr ast.Expr, names []string) bool {
	if call, ok := expr.(*ast.CallExpr); ok && calls(call, "strings", "TrimSpace") {
		expr = call.Args[0]
	}
	name := ""
	switch root := expr.(type) {
	case *ast.Ident:
		name = root.Name
	case *ast.SelectorExpr:
		name = root.Sel.Name
	}
	return slices.Contains(names, strings.ToLower(name))
}

// joinedFilenames returns the names body places directly under the config root:
// the second argument of filepath.Join on a value named as the root, and in a
// function that resolves the root itself, of every two-argument Join.
func joinedFilenames(body *ast.BlockStmt, pkg string, anchored bool, roots []string, constants map[string]string) []string {
	var out []string
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) < 2 || !calls(call, "filepath", "Join") {
			return true
		}
		name, literal := literalText(call.Args[1])
		if namesConfigRoot(call.Args[0], roots) {
			switch arg := call.Args[1].(type) {
			case *ast.Ident:
				name = constants[pkg+"."+arg.Name]
			case *ast.SelectorExpr:
				if owner, ok := arg.X.(*ast.Ident); ok {
					name = constants[owner.Name+"."+arg.Sel.Name]
				}
			}
		} else if !anchored || !literal || len(call.Args) != 2 {
			return true
		}
		if name != "" && !strings.Contains(name, "/") {
			out = append(out, name)
		}
		return true
	})
	return out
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
