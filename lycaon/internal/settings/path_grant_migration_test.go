package settings_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestI7YAMLRewritePreservesExactCoverage checks invariant I7 for approvals.yaml:
// for generated old records (each old category and shape, any spelling) and targets,
// the rewritten path grant covers (target, access) if and only if the old record did.
func TestI7YAMLRewritePreservesExactCoverage(t *testing.T) {
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	childDir := filepath.Join(realDir, "sub")
	siblingDir := filepath.Join(base, "sibling")
	testutil.FailErr(t, "mkdir child", os.MkdirAll(childDir, 0o755))
	testutil.FailErr(t, "mkdir sibling", os.MkdirAll(siblingDir, 0o755))
	aliasDir := filepath.Join(base, "alias")
	testutil.FailErr(t, "symlink alias", os.Symlink(realDir, aliasDir))

	realFile := filepath.Join(realDir, "file.txt")
	childFile := filepath.Join(childDir, "deep.txt")
	siblingFile := filepath.Join(siblingDir, "other.txt")
	for _, f := range []string{realFile, childFile, siblingFile} {
		testutil.FailErr(t, "write file", os.WriteFile(f, []byte("x"), 0o600))
	}

	spellings := func(p string) []string {
		rel := strings.TrimPrefix(p, realDir)
		out := []string{p}
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			out = append(out, p+string(filepath.Separator))
		}
		if rel != p {
			out = append(out, aliasDir+rel)
		}
		return out
	}

	targets := []string{
		realDir,
		aliasDir,
		realFile,
		filepath.Join(aliasDir, "file.txt"),
		childDir,
		childFile,
		filepath.Join(aliasDir, "sub", "deep.txt"),
		siblingDir,
		siblingFile,
		filepath.Join(realDir, "missing-child.txt"),
	}
	accesses := []pathgrant.Access{pathgrant.AccessRead, pathgrant.AccessWrite}

	type oldSpec struct {
		name        string
		yamlSnippet func(spelling string) string
		oldCovers   func(spelling, target string, want pathgrant.Access) bool
	}

	expires := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339)
	owner := testutil.HostOwner().ID

	specs := []oldSpec{
		{
			name: "write_root",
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
			oldCovers: func(s, target string, want pathgrant.Access) bool {
				return pathgrant.Covers(pathgrant.Path{Path: s, Access: pathgrant.AccessWrite, Tree: true}, target, want)
			},
		},
		{
			name: "path_granted_path_read_exact",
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
			oldCovers: func(s, target string, want pathgrant.Access) bool {
				return pathgrant.Covers(pathgrant.Path{Path: s, Access: pathgrant.AccessRead, Tree: false}, target, want)
			},
		},
		{
			name: "path_granted_path_read_tree",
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
			oldCovers: func(s, target string, want pathgrant.Access) bool {
				return pathgrant.Covers(pathgrant.Path{Path: s, Access: pathgrant.AccessRead, Tree: true}, target, want)
			},
		},
		{
			name: "path_granted_path_write_exact",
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
			oldCovers: func(s, target string, want pathgrant.Access) bool {
				return pathgrant.Covers(pathgrant.Path{Path: s, Access: pathgrant.AccessWrite, Tree: false}, target, want)
			},
		},
		{
			name: "path_granted_path_write_tree",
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
			oldCovers: func(s, target string, want pathgrant.Access) bool {
				return pathgrant.Covers(pathgrant.Path{Path: s, Access: pathgrant.AccessWrite, Tree: true}, target, want)
			},
		},
		{
			name: "path_legacy_exact_without_granted_path",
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
			oldCovers: func(s, target string, want pathgrant.Access) bool {
				return pathgrant.Covers(pathgrant.Path{Path: s, Access: pathgrant.AccessWrite, Tree: false}, target, want)
			},
		},
	}

	grantAnchors := []string{realDir, realFile}
	for _, spec := range specs {
		for _, anchor := range grantAnchors {
			for _, spelling := range spellings(anchor) {
				t.Run(spec.name+"/"+filepath.Base(anchor), func(t *testing.T) {
					yamlPath := filepath.Join(t.TempDir(), "approvals.yaml")
					testutil.FailErr(t, "write fixture", os.WriteFile(yamlPath, []byte(spec.yamlSnippet(spelling)), 0o600))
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
					if g.Path.Path != pathgrant.Canonical(spelling) {
						t.Fatalf("rewritten path %q != canonical %q", g.Path.Path, pathgrant.Canonical(spelling))
					}
					for _, target := range targets {
						for _, want := range accesses {
							oldOK := spec.oldCovers(spelling, target, want)
							newOK := pathgrant.Covers(*g.Path, target, want)
							if newOK != oldOK {
								t.Fatalf("I7 violated for %s spelling=%q target=%q access=%s: old=%v new=%v (grant=%+v)",
									spec.name, spelling, target, want, oldOK, newOK, *g.Path)
							}
						}
					}
				})
			}
		}
	}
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
	rc1Fixture := fmt.Sprintf(`approval_posture: balanced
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
