package sourcecatalog

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/testutil"
)

// staticCatalogMetaIndex simulates a warm clean catalog whose DiscoverFiles
// emits only (size, mtime) prefixes (CatalogMetaOnly: true), matching
// cleanDeclIndex.DiscoverFiles in production.
type staticCatalogMetaIndex struct {
	instance uint64
	revision uint64
	rootDir  string
	files    []string
}

func (s *staticCatalogMetaIndex) Instance() uint64 { return s.instance }
func (s *staticCatalogMetaIndex) Revision() uint64 { return s.revision }
func (s *staticCatalogMetaIndex) Close() error     { return nil }
func (s *staticCatalogMetaIndex) ValidateCoverage(context.Context) (uint64, uint64, bool) {
	return s.instance, s.revision, true
}

func (s *staticCatalogMetaIndex) DiscoverFiles(_ context.Context, subtree string) ([]declindex.DiscoveredFile, error) {
	out := make([]declindex.DiscoveredFile, 0, len(s.files))
	for _, rel := range s.files {
		if !declindex.PathInSubtree(rel, subtree) {
			continue
		}
		info, err := os.Lstat(filepath.Join(s.rootDir, filepath.FromSlash(rel)))
		if err != nil {
			continue
		}
		out = append(out, declindex.DiscoveredFile{
			Path:            rel,
			RevisionKey:     declindex.CatalogMetaPrefix(info.Size(), info.ModTime()),
			CatalogMetaOnly: true,
			Size:            info.Size(),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// oracleAuthorizedDeclarations independently reads the authorized fixture files
// directly from disk (with optional draft overlays) without consulting
// sourcecatalog or declindex.
func oracleAuthorizedDeclarations(t *testing.T, rootDir string, scope FileScope, drafts map[string]string) []string {
	t.Helper()
	var names []string
	err := filepath.WalkDir(rootDir, func(abs string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(rootDir, abs)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !scope.IncludeHidden && hiddenIndexPath(rel) {
			return nil
		}
		if scope.Audience != HumanAudience && agentMetadataPath(rel) {
			return nil
		}
		var content string
		if draft, ok := drafts[rel]; ok {
			content = draft
		} else {
			raw, readErr := os.ReadFile(abs)
			if readErr != nil {
				return readErr
			}
			content = string(raw)
		}
		for _, line := range strings.Split(content, "\n") {
			fields := strings.Fields(strings.TrimSpace(line))
			if len(fields) >= 3 && fields[0] == "DECL" {
				names = append(names, fields[2])
			}
		}
		return nil
	})
	testutil.FailErr(t, "oracle walk", err)
	sort.Strings(names)
	return names
}

func rowNames(rows []declindex.DeclarationRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Name
	}
	sort.Strings(out)
	return out
}

// TestF19DeclarationConsumerObservesCurrentAuthorizedGeneration proves that
// declaration readers observe the current authorized source generation across
// cold root walks and warm catalog-only (CatalogMetaOnly) discovery, including
// equal-size preserved-mtime in-place overwrites, same-tick atomic rename
// replacements, excluded-file mutations, draft overlays, and permission
// revocations, while keeping work counters verified separately from content.
func TestF19DeclarationConsumerObservesCurrentAuthorizedGeneration(t *testing.T) {
	modes := []struct {
		name            string
		catalogMetaOnly bool
	}{
		{name: "cold_walk", catalogMetaOnly: false},
		{name: "warm_catalog_meta_only", catalogMetaOnly: true},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			ctx := t.Context()
			rootDir := t.TempDir()
			storeDir := t.TempDir()
			ext := &stubDeclExtractor{version: "f19-v1"}

			writeDeclFile(t, rootDir, "same.go", "DECL function AAAA\n")
			writeDeclFile(t, rootDir, ".hidden.go", "DECL function HID1\n")
			target := filepath.Join(rootDir, "same.go")
			hidden := filepath.Join(rootDir, ".hidden.go")

			origMod := time.Now().Add(-time.Hour).Truncate(time.Second)
			testutil.FailErr(t, "age target mtime", os.Chtimes(target, origMod, origMod))
			hiddenMod := origMod
			testutil.FailErr(t, "age hidden mtime", os.Chtimes(hidden, hiddenMod, hiddenMod))

			// Pin Changed to either a fresh coarse tick (within racyStatWindow, to
			// exercise same-tick in-place overwrite detection) or an aged fixed tick
			// (outside racyStatWindow, to prove dev:ino distinguishes same-tick
			// atomic rename replacements without relying on racy content digests).
			var pinnedChanged atomic.Int64
			freshTick := time.Now().UnixNano()
			agedTick := time.Now().Add(-time.Hour).UnixNano()
			mgr := declindex.NewManager(declindex.Host{
				DirPath: func() (string, error) { return storeDir, nil },
				StampOf: func(info os.FileInfo) declindex.FileStamp {
					st := fileStampOf(info)
					if ts := pinnedChanged.Load(); ts != 0 {
						st.Changed = ts
					}
					return st
				},
				PathAllowed: func(rel string, s declindex.Scope) bool {
					if skippedIndexPath(rel) {
						return false
					}
					if !s.HumanAudience && agentMetadataPath(rel) {
						return false
					}
					if !s.IncludeHidden && hiddenIndexPath(rel) {
						return false
					}
					return true
				},
			})
			t.Cleanup(func() { testutil.FailErr(t, "drain manager", mgr.Drain(context.Background())) })

			catIdx := &staticCatalogMetaIndex{
				instance: 1,
				revision: 1,
				rootDir:  rootDir,
				files:    []string{"same.go", ".hidden.go"},
			}
			agentScope := FileScope{Audience: AgentAudience, IncludeHidden: false}

			query := func(drafts map[string]string) declindex.DeclarationResult {
				t.Helper()
				var overlay declindex.DeclarationDraftOverlay
				if len(drafts) > 0 {
					overlay = make(declindex.DeclarationDraftOverlay, len(drafts))
					for k, v := range drafts {
						overlay[k] = []byte(v)
					}
				}
				q := declindex.Query{
					ProjectID: "p1",
					RootID:    "r1",
					RootPath:  rootDir,
					Scope:     toDeclScope(agentScope),
					Drafts:    overlay,
					Extractor: ext,
				}
				if mode.catalogMetaOnly {
					// Advance catalog revision per query to force CatalogMetaOnly
					// reconciliation without calling InvalidateRoot.
					catIdx.revision++
					q.OpenCleanIndex = func(context.Context) (declindex.CleanIndex, bool) {
						return catIdx, true
					}
				}
				res, err := mgr.Enumerate(ctx, "p1:r1", q)
				testutil.FailErr(t, "enumerate", err)
				return res
			}

			// 1. Initial read matches independent oracle (pinned to fresh coarse tick).
			pinnedChanged.Store(freshTick)
			r1 := query(nil)
			if r1.Incomplete {
				t.Fatalf("initial read incomplete: %+v", r1)
			}
			if got, want := rowNames(r1.Rows), oracleAuthorizedDeclarations(t, rootDir, agentScope, nil); !slices.Equal(got, want) {
				t.Fatalf("initial rows = %v, want %v", got, want)
			}
			if mode.catalogMetaOnly && r1.TreeWalks != 0 {
				t.Fatalf("catalog-only initial TreeWalks = %d, want 0", r1.TreeWalks)
			}

			// 2. Unchanged second read must reuse cached declarations with 0 extractor parses.
			callsBefore := ext.calls.Load()
			rUnchanged := query(nil)
			if rUnchanged.Incomplete || rUnchanged.FilesScanned != 0 || ext.calls.Load() != callsBefore || rUnchanged.FilesReused != 1 {
				t.Fatalf("unchanged read = scanned:%d reused:%d callsDelta:%d incomplete:%v, want 0/1/0/false",
					rUnchanged.FilesScanned, rUnchanged.FilesReused, ext.calls.Load()-callsBefore, rUnchanged.Incomplete)
			}
			if got, want := rowNames(rUnchanged.Rows), oracleAuthorizedDeclarations(t, rootDir, agentScope, nil); !slices.Equal(got, want) {
				t.Fatalf("unchanged rows = %v, want %v", got, want)
			}

			// 3. Same-tick in-place same-size preserved-mtime overwrite (identical size, mtime, ctime, mode, dev, ino).
			testutil.FailErr(t, "in-place overwrite", os.WriteFile(target, []byte("DECL function BBBB\n"), 0o644))
			testutil.FailErr(t, "preserve mtime", os.Chtimes(target, origMod, origMod))
			r2 := query(nil)
			if r2.Incomplete {
				t.Fatalf("after same-tick in-place overwrite incomplete: %+v", r2)
			}
			if got, want := rowNames(r2.Rows), oracleAuthorizedDeclarations(t, rootDir, agentScope, nil); !slices.Equal(got, want) {
				t.Fatalf("after same-tick in-place overwrite rows = %v, want %v", got, want)
			}
			if r2.FilesScanned < 1 {
				t.Fatalf("expected rescan after same-tick in-place overwrite, got FilesScanned=%d", r2.FilesScanned)
			}

			// 4. Same-tick atomic rename replacement outside the racy window
			// (aged Changed tick -> no racy digest; new inode with same size,
			// preserved mtime, same ctime, same mode).
			pinnedChanged.Store(agedTick)
			// Establish baseline with aged Changed tick first.
			rAged := query(nil)
			if rAged.Incomplete {
				t.Fatalf("aged baseline incomplete: %+v", rAged)
			}
			tmp := filepath.Join(rootDir, ".tmp_f19")
			testutil.FailErr(t, "write tmp", os.WriteFile(tmp, []byte("DECL function CCCC\n"), 0o644))
			testutil.FailErr(t, "chtimes tmp", os.Chtimes(tmp, origMod, origMod))
			testutil.FailErr(t, "rename tmp", os.Rename(tmp, target))
			r3 := query(nil)
			if r3.Incomplete {
				t.Fatalf("after same-tick atomic rename incomplete: %+v", r3)
			}
			if got, want := rowNames(r3.Rows), oracleAuthorizedDeclarations(t, rootDir, agentScope, nil); !slices.Equal(got, want) {
				t.Fatalf("after same-tick atomic rename rows = %v, want %v", got, want)
			}
			if r3.FilesScanned < 1 {
				t.Fatalf("expected rescan after same-tick atomic rename, got FilesScanned=%d", r3.FilesScanned)
			}

			// 5. Mutating only an excluded file (.hidden.go) cannot alter authorized agent output.
			testutil.FailErr(t, "replace excluded hidden", os.WriteFile(hidden, []byte("DECL function HID2\n"), 0o644))
			testutil.FailErr(t, "preserve hidden mtime", os.Chtimes(hidden, hiddenMod, hiddenMod))
			callsBefore = ext.calls.Load()
			rExcluded := query(nil)
			if rExcluded.Incomplete || rExcluded.FilesScanned != 0 || ext.calls.Load() != callsBefore {
				t.Fatalf("excluded-only edit caused scan: scanned=%d callsDelta=%d incomplete=%v",
					rExcluded.FilesScanned, ext.calls.Load()-callsBefore, rExcluded.Incomplete)
			}
			if got, want := rowNames(rExcluded.Rows), oracleAuthorizedDeclarations(t, rootDir, agentScope, nil); !slices.Equal(got, want) {
				t.Fatalf("after excluded-only edit rows = %v, want %v", got, want)
			}

			// 6. Draft overlay shadows disk replacement; clearing draft reveals the current disk replacement.
			drafts := map[string]string{"same.go": "DECL function DDDD\n"}
			rDraft := query(drafts)
			if got, want := rowNames(rDraft.Rows), oracleAuthorizedDeclarations(t, rootDir, agentScope, drafts); !slices.Equal(got, want) {
				t.Fatalf("with draft rows = %v, want %v", got, want)
			}
			tmp2 := filepath.Join(rootDir, ".tmp_f19_2")
			testutil.FailErr(t, "write tmp2", os.WriteFile(tmp2, []byte("DECL function EEEE\n"), 0o644))
			testutil.FailErr(t, "chtimes tmp2", os.Chtimes(tmp2, origMod, origMod))
			testutil.FailErr(t, "rename tmp2", os.Rename(tmp2, target))
			rAfterDraft := query(nil)
			if got, want := rowNames(rAfterDraft.Rows), oracleAuthorizedDeclarations(t, rootDir, agentScope, nil); !slices.Equal(got, want) {
				t.Fatalf("after clearing draft over replacement rows = %v, want %v", got, want)
			}

			// 7. Permission revocation fails closed even when CatalogMetaOnly still carries old (size, mtime).
			if runtime.GOOS != "windows" && os.Geteuid() != 0 {
				pinnedChanged.Store(0)
				testutil.FailErr(t, "chmod 0000", os.Chmod(target, 0o000))
				t.Cleanup(func() { _ = os.Chmod(target, 0o644) })
				rRevoked := query(nil)
				if !rRevoked.Incomplete || !slices.Contains(rRevoked.IncompleteReasons, "permission_denied") || len(rRevoked.Rows) != 0 {
					t.Fatalf("after permission revocation expected incomplete permission_denied with 0 rows, got incomplete=%v reasons=%v rows=%+v",
						rRevoked.Incomplete, rRevoked.IncompleteReasons, rRevoked.Rows)
				}
			}
		})
	}
}
