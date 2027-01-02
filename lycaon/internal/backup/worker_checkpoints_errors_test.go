package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

type checkpointErrorFixture struct {
	database      *db.Store
	root          string
	branchRel     string
	storeDir      string
	metaPath      string
	manifestPath  string
	finalBlobPath string
	gitObjectPath string
	commitOID     string
	files         map[string]archiveSource
}

func seedCheckpointErrorFixture(t *testing.T) checkpointErrorFixture {
	t.Helper()
	database := testdbfixture.Open(t, "store.db")
	root := testbaseline.DataDir(t, database)
	testdbseed.InsertProject(t, database, testdbseed.DefaultProjectID)

	branchRel := "worker-branches/0123456789abcdef/job-err"
	_, err := database.ExecContext(t.Context(),
		`INSERT INTO worker_jobs(id,project_id,agent_type,prompt,brief,workspace_relpath,created_at) VALUES('job-err',?,'implementer','work','work',?,'2026-01-01T00:00:00Z')`,
		testdbseed.DefaultProjectID, branchRel)
	testutil.FailErr(t, "insert worker job", err)

	storeDir := filepath.Join(root, "worker-recovery", "checkpoints")
	store, err := checkpoint.NewStore(storeDir)
	testutil.FailErr(t, "open checkpoint store", err)

	baseSHA, _, err := store.WriteBlobBytes([]byte("package before\n"))
	testutil.FailErr(t, "write base blob", err)
	finalSHA, finalPath, err := store.WriteBlobBytes([]byte("package after\n"))
	testutil.FailErr(t, "write final blob", err)

	srcRepo := t.TempDir()
	testutil.FailErr(t, "write repo file", os.WriteFile(filepath.Join(srcRepo, "main.go"), []byte("package after\n"), 0o644))
	gittest.InitCommit(t, srcRepo, "worker commit")
	commitOID := strings.TrimSpace(gittest.Run(t, srcRepo, "rev-parse", "HEAD"))
	treeOID := strings.TrimSpace(gittest.Run(t, srcRepo, "rev-parse", "HEAD^{tree}"))
	blobOID := strings.TrimSpace(gittest.Run(t, srcRepo, "rev-parse", "HEAD:main.go"))

	retainedObjectsDir := filepath.Join(root, "worker-branches", ".adapter", "privategit", "retained-store", "objects")
	testutil.FailErr(t, "copy git objects", filepath.WalkDir(filepath.Join(srcRepo, ".git", "objects"), func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		rel, err := filepath.Rel(filepath.Join(srcRepo, ".git", "objects"), path)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		dst := filepath.Join(retainedObjectsDir, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		return os.WriteFile(dst, raw, 0o644)
	}))

	cpManifest := checkpoint.Manifest{
		CheckpointID:  "cp-1",
		FormatVersion: checkpoint.FormatVersion,
		WorkerID:      "job-err",
		TaskID:        "job-err",
		ProjectID:     testdbseed.DefaultProjectID,
		Entries: []checkpoint.ManifestEntry{{
			Path:           layeredfs.QualifiedPath{RootID: "primary", Rel: "main.go"},
			Kind:           layeredfs.EntryRegular,
			ContentChanged: true,
			Final:          layeredfs.ChangeFinalAttr{Mode: 0o644, Size: int64(len("package after\n")), SHA256: finalSHA},
			Base:           layeredfs.BaseCapture{Kind: layeredfs.EntryRegular, Mode: 0o644, Size: int64(len("package before\n")), SHA256: baseSHA},
		}},
		PrivateGit: checkpoint.PrivateGitSnapshot{
			HeadRef:         "refs/heads/main",
			Refs:            map[string]string{"refs/heads/main": commitOID},
			RetainedObjects: []string{commitOID, treeOID, blobOID},
		},
	}
	cpBytes, err := json.MarshalIndent(cpManifest, "", "  ")
	testutil.FailErr(t, "marshal manifest", err)
	manifestPath := filepath.Join(storeDir, "checkpoints", "cp-1", "manifest.json")
	testutil.FailErr(t, "mkdir manifest", os.MkdirAll(filepath.Dir(manifestPath), 0o700))
	testutil.FailErr(t, "write manifest", os.WriteFile(manifestPath, cpBytes, 0o600))

	metaPath := filepath.Join(root, filepath.FromSlash(branchRel+".meta/state.json"))
	testutil.FailErr(t, "mkdir meta", os.MkdirAll(filepath.Dir(metaPath), 0o700))
	metaJSON := []byte(`{"format_version":2,"snapshot_complete":true,"last_published_checkpoint_id":"cp-1","checkpoint_store_dir":"` + filepath.ToSlash(storeDir) + `"}`)
	testutil.FailErr(t, "write meta", os.WriteFile(metaPath, metaJSON, 0o600))

	files := make(map[string]archiveSource)
	for _, relDir := range []string{"worker-recovery", "worker-branches"} {
		base := filepath.Join(root, relDir)
		testutil.FailErr(t, "walk "+relDir, filepath.WalkDir(base, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil || entry.IsDir() {
				return walkErr
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			files[filepath.ToSlash(rel)] = archiveSource{path: path, kind: fileKindRegular, mode: 0o644}
			return nil
		}))
	}

	gitObjectPath := filepath.Join(retainedObjectsDir, blobOID[:2], blobOID[2:])
	return checkpointErrorFixture{
		database:      database,
		root:          root,
		branchRel:     branchRel,
		storeDir:      storeDir,
		metaPath:      metaPath,
		manifestPath:  manifestPath,
		finalBlobPath: finalPath,
		gitObjectPath: gitObjectPath,
		commitOID:     commitOID,
		files:         files,
	}
}

func (fx checkpointErrorFixture) gitSnapshot(t *testing.T) checkpoint.PrivateGitSnapshot {
	t.Helper()
	raw, err := os.ReadFile(fx.manifestPath)
	testutil.FailErr(t, "read fixture manifest", err)
	var m checkpoint.Manifest
	testutil.FailErr(t, "unmarshal fixture manifest", json.Unmarshal(raw, &m))
	return m.PrivateGit
}

func (fx checkpointErrorFixture) finalBlobSHA() string {
	return filepath.Base(fx.finalBlobPath)
}

func TestWorkerCheckpointErrorsDistinguishDamageFromOperationalFailure(t *testing.T) {
	t.Parallel()
	type side string
	type surface string
	type fault string

	const (
		sideDisk    side = "disk"
		sideArchive side = "archive"

		surfManifest surface = "manifest"
		surfMetadata surface = "metadata"
		surfBlob     surface = "blob"
		surfGitList  surface = "git_list"

		faultMissing    fault = "missing"
		faultDamaged    fault = "damaged"
		faultUnreadable fault = "unreadable"
		faultCancelled  fault = "cancelled"
	)

	sides := []side{sideDisk, sideArchive}
	surfaces := []surface{surfManifest, surfMetadata, surfBlob, surfGitList}
	faults := []fault{faultMissing, faultDamaged, faultUnreadable, faultCancelled}

	for _, sd := range sides {
		for _, sf := range surfaces {
			for _, fl := range faults {
				name := string(sd) + "/" + string(sf) + "/" + string(fl)
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					fx := seedCheckpointErrorFixture(t)
					ctx := t.Context()

					targetPath := func() string {
						switch sf {
						case surfManifest:
							return fx.manifestPath
						case surfMetadata:
							return fx.metaPath
						case surfBlob:
							return fx.finalBlobPath
						case surfGitList:
							return fx.gitObjectPath
						default:
							t.Fatalf("unknown surface %q", sf)
							return ""
						}
					}()

					switch fl {
					case faultMissing:
						testutil.FailErr(t, "remove target", os.Remove(targetPath))
						if sd == sideArchive {
							rel, err := filepath.Rel(fx.root, targetPath)
							testutil.FailErr(t, "rel path", err)
							delete(fx.files, filepath.ToSlash(rel))
						}
					case faultDamaged:
						testutil.FailErr(t, "chmod target writable", os.Chmod(targetPath, 0o600))
						testutil.FailErr(t, "corrupt target", os.WriteFile(targetPath, []byte("not-valid-content"), 0o600))
					case faultUnreadable:
						testutil.FailErr(t, "chmod target unreadable", os.Chmod(targetPath, 0o000))
						t.Cleanup(func() { _ = os.Chmod(targetPath, 0o600) })
					case faultCancelled:
						cctx, cancel := context.WithCancel(ctx)
						cancel()
						ctx = cctx
					}

					var err error
					switch sd {
					case sideDisk:
						switch sf {
						case surfMetadata:
							var found bool
							_, found, err = readWorkerCheckpointMetaOnDisk(ctx, fx.root, fx.branchRel)
							if fl == faultMissing {
								// A worker without metadata never published a checkpoint.
								if found || err != nil {
									t.Fatalf("missing metadata: found=%v err=%v", found, err)
								}
								return
							}
						case surfBlob:
							if fl == faultCancelled {
								err = verifyBlobOnDisk(ctx, fx.storeDir, fx.finalBlobSHA(), -1)
							} else {
								err = verifyCheckpointChainOnDisk(ctx, fx.root, fx.branchRel, fx.storeDir, "cp-1", nil)
							}
						case surfGitList:
							if fl == faultCancelled {
								err = verifyCheckpointGitClosureOnDisk(ctx, fx.root, fx.branchRel, fx.storeDir, "cp-1", fx.gitSnapshot(t))
							} else {
								err = verifyCheckpointChainOnDisk(ctx, fx.root, fx.branchRel, fx.storeDir, "cp-1", nil)
							}
						default:
							err = verifyCheckpointChainOnDisk(ctx, fx.root, fx.branchRel, fx.storeDir, "cp-1", nil)
						}
					case sideArchive:
						switch {
						case fl == faultCancelled && sf == surfManifest:
							_, _, err = findCheckpointManifestInFiles(ctx, "cp-1", fx.files)
						case fl == faultCancelled && sf == surfBlob:
							err = verifyBlobInFiles(ctx, archiveCheckpointStoreRel, fx.finalBlobSHA(), -1, fx.files)
						case fl == faultCancelled && sf == surfGitList:
							err = verifyCheckpointGitClosureInFiles(ctx, fx.branchRel, archiveCheckpointStoreRel, "cp-1", fx.gitSnapshot(t), fx.files)
						default:
							err = validateWorkerCheckpoints(ctx, fx.database, fx.files, nil, func(string) bool { return false })
						}
					}

					if err == nil {
						t.Fatalf("%s: expected error, got nil", name)
					}
					switch fl {
					case faultMissing, faultDamaged:
						if !errors.Is(err, ErrInvalid) {
							t.Fatalf("%s: err = %v, want ErrInvalid", name, err)
						}
					case faultUnreadable:
						if errors.Is(err, ErrInvalid) {
							t.Fatalf("%s: unreadable file must not become ErrInvalid: %v", name, err)
						}
					case faultCancelled:
						if errors.Is(err, ErrInvalid) {
							t.Fatalf("%s: cancelled context must not become ErrInvalid: %v", name, err)
						}
						if !errors.Is(err, context.Canceled) {
							t.Fatalf("%s: err = %v, want context.Canceled", name, err)
						}
					}
				})
			}
		}
	}
}

func TestUnsealedBranchTreesStopsAndNamesWorkerOnUnreadableOrCancelledCheckpoint(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		cancel    bool
		chmodFile bool
	}{
		{name: "unreadable", chmodFile: true},
		{name: "cancelled", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := seedCheckpointErrorFixture(t)
			// Ensure the worker's branch tree exists on disk.
			branchDir := filepath.Join(fx.root, filepath.FromSlash(fx.branchRel))
			testutil.FailErr(t, "mkdir branch tree", os.MkdirAll(branchDir, 0o700))

			ctx := t.Context()
			if tc.chmodFile {
				testutil.FailErr(t, "chmod manifest unreadable", os.Chmod(fx.manifestPath, 0o000))
				t.Cleanup(func() { _ = os.Chmod(fx.manifestPath, 0o600) })
			}
			if tc.cancel {
				cctx, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cctx
			}

			_, err := unsealedBranchTrees(ctx, fx.root, fx.database)
			if err == nil {
				t.Fatalf("%s: expected error stopping backup, got nil", tc.name)
			}
			if errors.Is(err, ErrInvalid) {
				t.Fatalf("%s: operational failure must not become ErrInvalid: %v", tc.name, err)
			}
			if !tc.cancel && !strings.Contains(err.Error(), fx.branchRel) {
				t.Fatalf("%s: error %q must name worker %q", tc.name, err.Error(), fx.branchRel)
			}
			if tc.cancel && !errors.Is(err, context.Canceled) {
				t.Fatalf("%s: err = %v, want context.Canceled", tc.name, err)
			}
		})
	}
}

// Only a check that Git finished and refused condemns a checkpoint.
func TestGitVerdictCondemnsOnlyAFinishedRefusal(t *testing.T) {
	t.Parallel()
	cut := fmt.Errorf("%w at 1 bytes", exec.ErrOutputTruncated)
	for _, tc := range []struct {
		code   int
		err    error
		passes bool
		damage bool
	}{
		{code: 0, passes: true},
		{code: 0, err: cut},
		{code: 1, damage: true},
		{code: gitFatalExit, damage: true},
		{code: 1, err: cut, damage: true},
		{code: gitFatalExit + 9},
		{code: gitFatalExit + 9, err: cut},
		{code: 1, err: context.Canceled},
		{code: -1, err: context.DeadlineExceeded},
	} {
		err := gitVerdict("check", []byte("output"), tc.code, tc.err)
		if (err == nil) != tc.passes || errors.Is(err, ErrInvalid) != tc.damage {
			t.Errorf("code %d, error %v: verdict %v, want passes=%v damage=%v", tc.code, tc.err, err, tc.passes, tc.damage)
		}
		if tc.err != nil && !tc.damage && !errors.Is(err, tc.err) {
			t.Errorf("code %d: verdict %v lost its cause %v", tc.code, err, tc.err)
		}
	}
}
