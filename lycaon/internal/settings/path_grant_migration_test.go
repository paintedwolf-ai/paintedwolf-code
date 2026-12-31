package settings_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// independentYAMLCanonical resolves a path spelling without calling pathgrant:
// expands leading ~, cleans .. and trailing slashes, and resolves symlinks via
// filepath.EvalSymlinks from the nearest existing ancestor.
func independentYAMLCanonical(raw, home string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if raw == "~" {
		raw = home
	} else if strings.HasPrefix(raw, "~/") {
		raw = filepath.Join(home, raw[2:])
	}
	cleaned := filepath.Clean(raw)
	if !filepath.IsAbs(cleaned) {
		return ""
	}
	var tail []string
	cur := cleaned
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return cleaned
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// independentYAMLOldCovers computes legacy coverage independently of pathgrant.Covers.
func independentYAMLOldCovers(grantSpelling string, grantWrite, grantTree bool, targetSpelling string, want pathgrant.Access, home string, foldsCase bool) bool {
	if want == pathgrant.AccessWrite && !grantWrite {
		return false
	}
	g := independentYAMLCanonical(grantSpelling, home)
	t := independentYAMLCanonical(targetSpelling, home)
	if g == "" || t == "" {
		return false
	}
	if foldsCase {
		g = strings.ToLower(g)
		t = strings.ToLower(t)
	}
	if t == g {
		return true
	}
	if !grantTree {
		return false
	}
	sep := string(filepath.Separator)
	if !strings.HasSuffix(g, sep) {
		g += sep
	}
	return strings.HasPrefix(t, g)
}

func swapASCIIAlphaCase(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z':
			b.WriteByte(c - 'a' + 'A')
		case c >= 'A' && c <= 'Z':
			b.WriteByte(c - 'A' + 'a')
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

type legacyYAMLGrantSpec struct {
	name        string
	grantWrite  bool
	grantTree   bool
	yamlSnippet func(spelling string) string
}

func legacyYAMLGrantSpecs(expires, owner string) []legacyYAMLGrantSpec {
	return []legacyYAMLGrantSpec{
		{
			name:       "write_root",
			grantWrite: true,
			grantTree:  true,
			yamlSnippet: func(s string) string {
				return fmt.Sprintf(`grants:
  - id: grant_wr
    scope: device
    category: write_root
    pattern: %q
    title: Allow write root
    coverage: writes within %s
    expires_at: %s
    granted_by_person_id: %s
`, s, s, expires, owner)
			},
		},
		{
			name:       "path_granted_path_read_exact",
			grantWrite: false,
			grantTree:  false,
			yamlSnippet: func(s string) string {
				return fmt.Sprintf(`grants:
  - id: grant_re
    scope: device
    category: path
    pattern: %q
    title: Allow read
    coverage: reads of %s
    expires_at: %s
    granted_by_person_id: %s
    granted_path:
      path: %q
      write: false
      tree: false
`, s, s, expires, owner, s)
			},
		},
		{
			name:       "path_granted_path_read_tree",
			grantWrite: false,
			grantTree:  true,
			yamlSnippet: func(s string) string {
				return fmt.Sprintf(`grants:
  - id: grant_rt
    scope: device
    category: path
    pattern: %q
    title: Allow read tree
    coverage: reads of %s
    expires_at: %s
    granted_by_person_id: %s
    granted_path:
      path: %q
      write: false
      tree: true
`, s, s, expires, owner, s)
			},
		},
		{
			name:       "path_granted_path_write_exact",
			grantWrite: true,
			grantTree:  false,
			yamlSnippet: func(s string) string {
				return fmt.Sprintf(`grants:
  - id: grant_we
    scope: device
    category: path
    pattern: %q
    title: Allow write exact
    coverage: writes to %s
    expires_at: %s
    granted_by_person_id: %s
    granted_path:
      path: %q
      write: true
      tree: false
`, s, s, expires, owner, s)
			},
		},
		{
			name:       "path_granted_path_write_tree",
			grantWrite: true,
			grantTree:  true,
			yamlSnippet: func(s string) string {
				return fmt.Sprintf(`grants:
  - id: grant_wt
    scope: device
    category: path
    pattern: %q
    title: Allow write tree
    coverage: writes within %s
    expires_at: %s
    granted_by_person_id: %s
    granted_path:
      path: %q
      write: true
      tree: true
`, s, s, expires, owner, s)
			},
		},
		{
			name:       "path_legacy_exact_without_granted_path",
			grantWrite: true,
			grantTree:  false,
			yamlSnippet: func(s string) string {
				return fmt.Sprintf(`grants:
  - id: grant_pe
    scope: device
    category: path
    pattern: %q
    title: Allow exact path
    coverage: operations on %s
    expires_at: %s
    granted_by_person_id: %s
`, s, s, expires, owner)
			},
		},
	}
}

// TestI7YAMLRewritePreservesExactCoverage checks invariant I7 for approvals.yaml:
// over generated old records (every old category and shape, and spellings with
// canonical, symlink alias, trailing slash, .., ~, and case variant on
// case-folding volumes) and inside/outside/beside/missing targets for read and
// write, the rewritten path grant covers (target, access) iff the independent
// legacy oracle does.
func TestI7YAMLRewritePreservesExactCoverage(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	realDir := filepath.Join(fakeHome, "RealDir")
	childDir := filepath.Join(realDir, "Sub")
	besideDir := filepath.Join(fakeHome, "RealDir-Beside")
	outsideDir := filepath.Join(fakeHome, "Outside")
	dotdotPivot := filepath.Join(fakeHome, "Pivot")
	for _, d := range []string{childDir, besideDir, outsideDir, dotdotPivot} {
		testutil.FailErr(t, "mkdir "+d, os.MkdirAll(d, 0o755))
	}
	aliasDir := filepath.Join(fakeHome, "AliasDir")
	testutil.FailErr(t, "symlink alias", os.Symlink(realDir, aliasDir))

	realFile := filepath.Join(realDir, "File.txt")
	childFile := filepath.Join(childDir, "Deep.txt")
	besideFile := filepath.Join(besideDir, "File.txt")
	outsideFile := filepath.Join(outsideDir, "Other.txt")
	for _, f := range []string{realFile, childFile, besideFile, outsideFile} {
		testutil.FailErr(t, "write file", os.WriteFile(f, []byte("x"), 0o600))
	}

	foldsCase := confine.FoldsCase(realDir)

	type spellingCase struct {
		label string
		raw   string
	}
	genSpellings := func(p string) []spellingCase {
		isDir := false
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			isDir = true
		}
		relHome, err := filepath.Rel(fakeHome, p)
		testutil.FailErr(t, "rel home", err)
		sep := string(filepath.Separator)
		out := []spellingCase{
			{label: "canonical", raw: p},
			{label: "dotdot", raw: dotdotPivot + sep + ".." + sep + relHome},
			{label: "tilde", raw: "~/" + filepath.ToSlash(relHome)},
		}
		if isDir {
			out = append(out, spellingCase{label: "trailing_slash", raw: p + string(filepath.Separator)})
		}
		if relReal := strings.TrimPrefix(p, realDir); relReal != p {
			alias := aliasDir + relReal
			out = append(out, spellingCase{label: "alias", raw: alias})
			if isDir {
				out = append(out, spellingCase{label: "alias_trailing_slash", raw: alias + string(filepath.Separator)})
			}
		}
		if foldsCase {
			dir, base := filepath.Split(p)
			out = append(out, spellingCase{label: "case_variant", raw: filepath.Join(dir, swapASCIIAlphaCase(base))})
		}
		return out
	}

	targets := []string{
		realDir,
		aliasDir,
		realFile,
		filepath.Join(aliasDir, "File.txt"),
		childDir,
		childFile,
		filepath.Join(aliasDir, "Sub", "Deep.txt"),
		filepath.Join(realDir, "MissingChild.txt"),
		filepath.Join(aliasDir, "MissingSub", "Leaf.txt"),
		besideDir,
		besideFile,
		outsideDir,
		outsideFile,
		filepath.Join(outsideDir, "Missing.txt"),
	}
	if foldsCase {
		targets = append(targets,
			filepath.Join(fakeHome, "realdir", "file.txt"),
			filepath.Join(fakeHome, "REALDIR", "SUB", "DEEP.TXT"),
		)
	}
	accesses := []pathgrant.Access{pathgrant.AccessRead, pathgrant.AccessWrite}

	expires := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
	specs := legacyYAMLGrantSpecs(expires, testutil.HostOwner().ID)

	grantAnchors := []string{realDir, realFile}
	for _, spec := range specs {
		for _, anchor := range grantAnchors {
			for _, sp := range genSpellings(anchor) {
				t.Run(spec.name+"/"+filepath.Base(anchor)+"/"+sp.label, func(t *testing.T) {
					yamlPath := filepath.Join(t.TempDir(), "approvals.yaml")
					rawYAML := spec.yamlSnippet(sp.raw)
					testutil.FailErr(t, "write fixture", os.WriteFile(yamlPath, []byte(rawYAML), 0o600))
					if sp.label == "dotdot" {
						sep := string(filepath.Separator)
						if !strings.Contains(sp.raw, sep+".."+sep) {
							t.Fatalf("dotdot spelling lost literal parent segment: %q", sp.raw)
						}
						onDisk, err := os.ReadFile(yamlPath)
						testutil.FailErr(t, "read dotdot fixture", err)
						if !strings.Contains(string(onDisk), "..") {
							t.Fatalf("dotdot YAML fixture lost literal parent segment:\n%s", string(onDisk))
						}
					}
					store, err := settings.NewApprovalStoreAt(yamlPath)
					testutil.FailErr(t, "load legacy approvals.yaml", err)
					grants := store.GlobalGrants()
					if len(grants) != 1 {
						t.Fatalf("grants = %d, want 1", len(grants))
					}
					g := grants[0]
					if g.Category != settings.ApprovalCategoryPath || g.Path == nil {
						t.Fatalf("rewritten grant must have category=path and path predicate: %+v", g)
					}
					for _, target := range targets {
						for _, want := range accesses {
							oldOK := independentYAMLOldCovers(sp.raw, spec.grantWrite, spec.grantTree, target, want, fakeHome, foldsCase)
							newOK := pathgrant.Covers(*g.Path, target, want)
							if newOK != oldOK {
								t.Fatalf("I7 violated for %s spelling=%q target=%q access=%s: old=%v new=%v (grant=%+v)",
									spec.name, sp.raw, target, want, oldOK, newOK, *g.Path)
							}
						}
					}
				})
			}
		}
	}
}

func legacyRC1ApprovalsYAML(aliasWork, realDocs, secretFile, expires, owner string) string {
	return fmt.Sprintf(`approval_posture: balanced
rules:
  - category: write_root
    pattern: %s
    effect: ask
  - category: host
    pattern: example.com
    effect: deny
grants:
  - id: grant_rc1_wr
    scope: device
    category: write_root
    pattern: %s
    title: Allow on this device for 30 days
    coverage: writes within %s
    expires_at: %s
    expires_when: in 30 days or when revoked
    reask_when: a different write root is named
    granted_by_person_id: %s
  - id: grant_rc1_read_tree
    scope: project
    project_id: proj-rc1
    category: path
    pattern: %s
    title: Allow for this project for 7 days
    coverage: reads of %s
    expires_at: %s
    expires_when: in 7 days or when revoked
    reask_when: a path outside this folder
    granted_by_person_id: %s
    granted_path:
      path: %s
      write: false
      tree: true
  - id: grant_rc1_write_exact
    scope: device
    category: path
    pattern: %s
    title: Allow on this device for 30 days
    coverage: writes to %s
    expires_at: %s
    expires_when: in 30 days or when revoked
    reask_when: a different path
    granted_by_person_id: %s
    granted_path:
      path: %s
      write: true
      tree: false
  - id: grant_rc1_host
    scope: device
    category: host
    pattern: api.example.org
    title: Allow host
    coverage: api.example.org
    expires_at: %s
    expires_when: in 30 days or when revoked
    reask_when: host changes
    granted_by_person_id: %s
`, aliasWork, aliasWork, aliasWork, expires, owner,
		realDocs, realDocs, expires, owner, realDocs,
		secretFile, secretFile, expires, owner, secretFile,
		expires, owner)
}

// TestV103RC1ApprovalsYAMLFixtureRoundTrip verifies D11: a v1.0.3-rc1 approvals.yaml
// fixture loads, saves in the new shape on PutGlobal, and loads again to the same grants;
// an unknown category is refused with the file byte-identical afterwards.
func TestV103RC1ApprovalsYAMLFixtureRoundTrip(t *testing.T) {
	base := t.TempDir()
	realWork := filepath.Join(base, "work")
	realDocs := filepath.Join(base, "docs")
	testutil.FailErr(t, "mkdir work", os.MkdirAll(realWork, 0o755))
	testutil.FailErr(t, "mkdir docs", os.MkdirAll(realDocs, 0o755))
	aliasWork := filepath.Join(base, "work-link")
	testutil.FailErr(t, "symlink work", os.Symlink(realWork, aliasWork))
	secretFile := filepath.Join(realDocs, "notes.txt")
	testutil.FailErr(t, "write notes", os.WriteFile(secretFile, []byte("hi"), 0o600))

	expires := time.Now().UTC().Add(7 * 24 * time.Hour).Format(time.RFC3339)
	owner := testutil.HostOwner().ID
	rc1Fixture := legacyRC1ApprovalsYAML(aliasWork, realDocs, secretFile, expires, owner)

	yamlPath := filepath.Join(t.TempDir(), "approvals.yaml")
	testutil.FailErr(t, "write rc1 fixture", os.WriteFile(yamlPath, []byte(rc1Fixture), 0o600))

	store, err := settings.NewApprovalStoreAt(yamlPath)
	testutil.FailErr(t, "load v1.0.3-rc1 approvals.yaml", err)

	loaded := store.GlobalGrants()
	if len(loaded) != 4 {
		t.Fatalf("loaded grants = %d, want 4", len(loaded))
	}

	// Trigger a save via PutGlobal to write the new shape.
	cfg := settings.ApprovalConfig{
		Rules:   store.OverlayRules(),
		Grants:  loaded,
		Posture: store.Posture(),
	}
	testutil.FailErr(t, "PutGlobal in new shape", store.PutGlobal(cfg))

	savedBytes, err := os.ReadFile(yamlPath)
	testutil.FailErr(t, "read saved approvals.yaml", err)
	savedText := string(savedBytes)
	if strings.Contains(savedText, "write_root") {
		t.Fatalf("saved approvals.yaml still contains write_root:\n%s", savedText)
	}
	if strings.Contains(savedText, "granted_path") {
		t.Fatalf("saved approvals.yaml still contains granted_path:\n%s", savedText)
	}
	if !strings.Contains(savedText, "access: write") || !strings.Contains(savedText, "access: read") {
		t.Fatalf("saved approvals.yaml missing unified path predicate:\n%s", savedText)
	}

	// Reload and confirm identical grants and PathGrants coverage.
	reloaded, err := settings.NewApprovalStoreAt(yamlPath)
	testutil.FailErr(t, "reload saved approvals.yaml", err)
	reloadedGrants := reloaded.GlobalGrants()
	if len(reloadedGrants) != len(loaded) {
		t.Fatalf("reloaded grants = %d, want %d", len(reloadedGrants), len(loaded))
	}
	byID := map[string]settings.ApprovalGrant{}
	for _, g := range reloadedGrants {
		byID[g.ID] = g
	}
	wr := byID["grant_rc1_wr"]
	if wr.Category != settings.ApprovalCategoryPath || wr.Path == nil ||
		wr.Path.Path != pathgrant.Canonical(realWork) || wr.Path.Access != pathgrant.AccessWrite || !wr.Path.Tree {
		t.Fatalf("reloaded write_root grant = %+v", wr)
	}
	rt := byID["grant_rc1_read_tree"]
	if rt.Category != settings.ApprovalCategoryPath || rt.Path == nil ||
		rt.Path.Path != pathgrant.Canonical(realDocs) || rt.Path.Access != pathgrant.AccessRead || !rt.Path.Tree {
		t.Fatalf("reloaded read_tree grant = %+v", rt)
	}
	we := byID["grant_rc1_write_exact"]
	if we.Category != settings.ApprovalCategoryPath || we.Path == nil ||
		we.Path.Path != pathgrant.Canonical(secretFile) || we.Path.Access != pathgrant.AccessWrite || we.Path.Tree {
		t.Fatalf("reloaded write_exact grant = %+v", we)
	}

	gate := settings.NewRuleApprovalGate(reloaded, settingstest.EmptySources()).(*settings.RuleApprovalGate)
	if got := gate.PathGrants("", "proj-rc1"); len(got) != 3 {
		t.Fatalf("PathGrants(proj-rc1) = %+v, want 3", got)
	}
	if got := gate.PathGrants("", "other-project"); len(got) != 2 {
		t.Fatalf("PathGrants(other-project) = %+v, want 2 device grants", got)
	}

	// Unknown category must be refused without mutating the file.
	unknownPath := filepath.Join(t.TempDir(), "unknown.yaml")
	unknownRaw := []byte(fmt.Sprintf(`grants:
  - id: grant_unknown
    scope: device
    category: future_unknown_category
    pattern: /tmp/foo
    title: Unknown
    expires_at: %s
    granted_by_person_id: %s
`, expires, owner))
	testutil.FailErr(t, "write unknown category yaml", os.WriteFile(unknownPath, unknownRaw, 0o600))
	if _, err := settings.NewApprovalStoreAt(unknownPath); err == nil {
		t.Fatal("unknown category was accepted")
	}
	afterRaw, err := os.ReadFile(unknownPath)
	testutil.FailErr(t, "read refused unknown yaml", err)
	if !bytes.Equal(afterRaw, unknownRaw) {
		t.Fatal("refusing unknown category mutated approvals.yaml")
	}

	// Chat grants also flow through PathGrants.
	chatGrant := hitl.ApprovalGrant{
		ID:            "grant_chat_path",
		Scope:         hitl.ApprovalGrantScopeChat,
		ChatSessionID: "chat-1",
		ProjectID:     "proj-rc1",
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryPath,
			Pattern:  aliasWork,
			Path:     &pathgrant.Path{Path: aliasWork, Access: pathgrant.AccessRead, Tree: false},
		},
		Title: "Allow for this chat",
	}
	created, err := gate.ApplyGrant(chatGrant)
	testutil.FailErr(t, "ApplyGrant chat path", err)
	if !created {
		t.Fatal("chat path grant was not created")
	}
	if got := gate.PathGrants("chat-1", "proj-rc1"); len(got) != 4 {
		t.Fatalf("PathGrants(chat-1, proj-rc1) = %+v, want 4", got)
	}
}
