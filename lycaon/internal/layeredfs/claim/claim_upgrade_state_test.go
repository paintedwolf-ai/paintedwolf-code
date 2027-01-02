package claim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

type versionProbe struct {
	FormatVersion *int `json:"format_version"`
}

func LoadViewMetadata(path string) (ViewMetadataV2, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ViewMetadataV2{}, err
	}
	var vp versionProbe
	if err := json.Unmarshal(raw, &vp); err != nil || vp.FormatVersion == nil {
		return ViewMetadataV2{}, fmt.Errorf("%w: missing or unreadable format_version", ErrInvalidMetadata)
	}
	if *vp.FormatVersion != FormatVersionV2 {
		return ViewMetadataV2{}, fmt.Errorf("%w: version %d", ErrUnsupportedMetadataVersion, *vp.FormatVersion)
	}
	var meta ViewMetadataV2
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&meta); err != nil {
		return ViewMetadataV2{}, fmt.Errorf("%w: %w", ErrInvalidMetadata, err)
	}
	if err := validateViewMetadataV2(meta); err != nil {
		return ViewMetadataV2{}, err
	}
	return meta, nil
}

func TestViewMetadataRoundTripsAndRefusesUnknownShapesWithoutWrites(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	meta := ViewMetadataV2{
		Identity: ClaimIdentity{WorkerID: "job-42", ProjectID: "proj", ViewID: "view-42", SourceGeneration: 19},
		SelectedRoots: []RootMappingRecord{{
			RootID: "primary", Label: "primary", SourcePath: filepath.Join(tmp, "trunk"),
			WorkspacePath: filepath.Join(tmp, "branch", "primary"), IsPrimary: true,
		}},
		Adapter: AdapterMetadataFacts{
			AdapterID: adapter.AdapterEagerCopy, PreparationKind: adapter.PreparationMaterialized,
			SourceVisibility: adapter.VisibilityFixed,
		},
		JournalPath: filepath.Join(tmp, "branch", "journal"),
		Checkpoints: CheckpointMetadataRefs{LastPublishedCheckpointID: "cp-1"},
	}
	path := filepath.Join(tmp, "view-metadata.json")
	testutil.FailErr(t, "SaveViewMetadata", SaveViewMetadata(path, meta))
	loaded, err := LoadViewMetadata(path)
	testutil.FailErr(t, "LoadViewMetadata", err)
	if loaded.FormatVersion != FormatVersionV2 || loaded.Identity != meta.Identity || loaded.Adapter.AdapterID != adapter.AdapterEagerCopy ||
		loaded.Checkpoints.LastPublishedCheckpointID != "cp-1" {
		t.Fatalf("loaded metadata = %+v, want the saved record", loaded)
	}

	// Build the unknown-field negative case from the exact valid metadata payload so every
	// required field is valid and only DisallowUnknownFields rejects it.
	validRaw, err := os.ReadFile(path)
	testutil.FailErr(t, "read valid metadata", err)
	var withUnknown map[string]any
	testutil.FailErr(t, "unmarshal valid metadata", json.Unmarshal(validRaw, &withUnknown))
	withUnknown["unknown_shape"] = true
	unknownPayload, err := json.Marshal(withUnknown)
	testutil.FailErr(t, "marshal unknown_field metadata", err)

	for _, tc := range []struct {
		name    string
		payload string
		wantErr error
	}{
		{"v0", `{"format_version": 0, "job_id": "x"}`, ErrUnsupportedMetadataVersion},
		{"v1", `{"format_version": 1, "job_id": "x", "roots": []}`, ErrUnsupportedMetadataVersion},
		{"v3", `{"format_version": 3, "identity": {"worker_id": "w", "view_id": "v"}}`, ErrUnsupportedMetadataVersion},
		{"unknown_field", string(unknownPayload), ErrInvalidMetadata},
	} {
		badPath := filepath.Join(tmp, "bad-"+tc.name+".json")
		testutil.FailErr(t, "write "+tc.name, os.WriteFile(badPath, []byte(tc.payload), 0o600))
		if _, lErr := LoadViewMetadata(badPath); !errors.Is(lErr, tc.wantErr) {
			t.Fatalf("%s: expected %v, got %v", tc.name, tc.wantErr, lErr)
		}
		afterBytes, rErr := os.ReadFile(badPath)
		testutil.FailErr(t, "read after "+tc.name, rErr)
		if string(afterBytes) != tc.payload {
			t.Fatalf("%s: refused metadata file was mutated on disk: got %q, want %q", tc.name, string(afterBytes), tc.payload)
		}
	}
}

func TestAFailedCheckpointLeavesAMaterializedWorkspaceReady(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	trunk := filepath.Join(tmp, "trunk")
	testutil.FailErr(t, "mkdir trunk", os.MkdirAll(trunk, 0o755))
	gittest.Init(t, trunk)
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(trunk, "hello.txt"), []byte("hello\n"), 0o644))
	gittest.CommitAll(t, trunk, "initial commit")

	// A workspace under the preparation limit materializes without consulting a mount.
	unavailableMount := adaptertest.NewMounted(adaptertest.MountedConfig{
		AdapterID: adapter.AdapterFUSELinux,
		TargetOS:  "linux",
		MountProbeFn: func(_ context.Context, _, _ string) (adapter.ReasonCode, string, error) {
			return adapter.ReasonFUSEDeviceUnavailable, "/dev/fuse missing", errors.New("no fuse")
		},
	})
	coord := newSelectingClaims(adapter.NewSelector("linux", unavailableMount, unavailableMount, adapter.NewEagerCopyAdapter()))

	cv, snap, err := coord.claim(t.Context(), ClaimRequest{
		Identity:       ClaimIdentity{WorkerID: "w-mat", ProjectID: "proj-mat", ViewID: "v-mat", SourceGeneration: 3},
		Storage:        ClaimStorage{RuntimeDir: filepath.Join(tmp, "rt")},
		Grants:         []adapter.RootGrant{{RootID: "primary", Label: "primary", SourcePath: trunk, IsPrimary: true}},
		FocusPathHints: []string{"hello.txt"},
	})
	testutil.FailErr(t, "claim materialized", err)
	defer func() { _, _ = coord.ReleaseWorkerView(t.Context(), "v-mat", nil) }()

	if snap.Adapter.AdapterID != adapter.AdapterEagerCopy || snap.Readiness != StateReady ||
		snap.Adapter.SelectionReason != adapter.SelectionUnderBudget ||
		snap.Adapter.CopiedEntries == 0 || snap.Adapter.CopiedBytes == 0 {
		t.Fatalf("expected a ready materialized workspace with its copy counted, got %+v", snap)
	}
	if len(cv.Metadata.Adapter.SeededGitRepos) == 0 {
		t.Fatalf("expected materialized claim to discover and initialize git repo during seed, got %+v", cv.Metadata.Adapter)
	}

	failed, err := coord.RecordCheckpointFailure("v-mat", "cp-attempt-1", adapter.ReasonBarrierFailed, "disk full writing checkpoint")
	testutil.FailErr(t, "RecordCheckpointFailure", err)
	if failed.Readiness != StateReady || failed.Checkpoint.State != CheckpointFailedPersistence || failed.Notice.Severity != SeverityWarning {
		t.Fatalf("a failed checkpoint must not make the workspace unready, got %+v", failed)
	}

	published, err := coord.RecordCheckpointPublished("v-mat", "cp-attempt-1")
	testutil.FailErr(t, "RecordCheckpointPublished", err)
	if published.Checkpoint.State != CheckpointPublished || published.Checkpoint.LatestCheckpointID != "cp-attempt-1" {
		t.Fatalf("expected published checkpoint state, got %+v", published.Checkpoint)
	}
}

func TestClaimInterruptedAtEachBoundaryLeavesNoReadyPartialWorkerOrLeakedRetention(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	testutil.FailErr(t, "mkdir src", os.MkdirAll(src, 0o755))
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(src, "f.txt"), []byte("v1\n"), 0o644))

	coord := newSelectingClaims(newMockMountedSelector(runtime.GOOS))
	ret := newTestRetentionRegistrar()
	grants := []adapter.RootGrant{{RootID: "primary", Label: "primary", SourcePath: src, IsPrimary: true}}

	_, _, err := coord.claim(t.Context(), ClaimRequest{
		Identity: ClaimIdentity{WorkerID: "survivor", ProjectID: "p", ViewID: "view-survivor"},
		Storage:  ClaimStorage{RuntimeDir: filepath.Join(tmp, "rt")},
		Grants:   grants,
		Hooks:    ClaimHooks{Retention: ret, VerifyConfinement: passingConfinement},
	})
	testutil.FailErr(t, "survivor claim", err)
	defer func() { _, _ = coord.ReleaseWorkerView(context.Background(), "view-survivor", ret) }()

	stages := []ClaimStage{
		StagePrepareAdapter,
		StageRegisterRetention,
		StageVerifyConfinement,
		StagePersistMetadata,
	}
	for _, stage := range stages {
		viewID := "view-fault-" + string(stage)
		metaPath := filepath.Join(tmp, "meta-"+string(stage)+".json")
		injected := errors.New("injected fault at " + string(stage))
		cv, snap, cErr := coord.claim(t.Context(), ClaimRequest{
			Identity: ClaimIdentity{WorkerID: "w-" + string(stage), ProjectID: "p", ViewID: viewID},
			Storage:  ClaimStorage{RuntimeDir: filepath.Join(tmp, "rt"), MetadataPath: metaPath},
			Grants:   grants,
			Hooks: ClaimHooks{
				Retention:         ret,
				VerifyConfinement: passingConfinement,
				Fault: func(_ context.Context, s ClaimStage) error {
					if s == stage {
						return injected
					}
					return nil
				},
			},
		})
		if !errors.Is(cErr, injected) || cv != nil || snap.Readiness != StateFailedPreparation {
			t.Fatalf("stage %s: expected injected fault and StateFailedPreparation, got cv=%v snap=%+v err=%v", stage, cv, snap, cErr)
		}
		if ret.activeCountForView(viewID) != 0 {
			t.Fatalf("stage %s: leaked retention claim for %s", stage, viewID)
		}
		if _, stErr := os.Stat(metaPath); !errors.Is(stErr, os.ErrNotExist) {
			t.Fatalf("stage %s: expected no committed metadata file, got err=%v", stage, stErr)
		}
		if ret.activeCountForView("view-survivor") != 1 {
			t.Fatalf("stage %s: survivor retention claim was disturbed", stage)
		}
	}

	if _, _, cErr := coord.claim(t.Context(), ClaimRequest{
		Identity: ClaimIdentity{WorkerID: "w-bad-conf", ProjectID: "p", ViewID: "view-bad-conf"},
		Storage:  ClaimStorage{RuntimeDir: filepath.Join(tmp, "rt")},
		Grants:   grants,
		Hooks: ClaimHooks{
			Retention: ret,
			VerifyConfinement: func(_ context.Context, _ *adapter.PreparedView) error {
				return errors.New("mount not usable inside sandbox")
			},
		},
	}); !errors.Is(cErr, ErrConfinementFailed) || ret.activeCountForView("view-bad-conf") != 0 {
		t.Fatalf("expected ErrConfinementFailed and 0 leaked retention claims, got %v", cErr)
	}
}
