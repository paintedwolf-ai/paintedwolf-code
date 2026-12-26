package sourcerelations_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestStageExternalVersionArgsPathBoundaries(t *testing.T) {
	store, _, outputDir, tctx := newLedgerFixture(t)
	ctx := t.Context()
	at := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	testutil.FailErr(t, "record a.txt", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "a.txt", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1",
		Op:             api.SourceChangeOpCreate,
		Origin:         api.SourceChangeOriginUser,
		SessionID:      "s1",
		Turn:           1,
		After:          []byte("plain-a\n"),
		TS:             at,
	}))
	vPlain, err := store.History.ResolveHead(ctx, "p1", sourcebranch.Trunk, "r1", "a.txt")
	testutil.FailErr(t, "resolve a.txt", err)

	allowAll := staticBoundary{profileOK: true, rulesOK: true, reach: recordrelations.Reach{Kinds: recordrelations.AllKinds()}}
	authCtx := allowAll.context(tctx)

	spellings := []struct {
		name   string
		prefix string
	}{
		{"at-output", "@output/"},
		{"dollar-output", "$output/"},
		{"braced-output", "${output}/"},
		{"abs-output", outputDir + "/"},
	}

	t.Run("escapes out of versions are not version addresses", func(t *testing.T) {
		escapes := []string{
			"versions/../x.txt",
			"versions/../../x.txt",
			"versions/" + vPlain.VersionID + "/../../x.txt",
			"versions/" + vPlain.VersionID + "/app/../../../x.txt",
		}
		for _, sp := range spellings {
			for _, rel := range escapes {
				arg := sp.prefix + rel
				argv, cleanup, err := sourcerelations.StageExternalVersionArgs(ctx, allowAll, authCtx, []string{"cat", arg})
				testutil.FailErr(t, "stage "+sp.name+" "+rel, err)
				cleanup()
				if argv[1] != arg {
					t.Fatalf("escape arg %q was rewritten to %q, want untouched", arg, argv[1])
				}
			}
		}
	})

	t.Run("ordinary versions across all spellings and tidied forms stage exact content", func(t *testing.T) {
		rel := "versions/" + vPlain.VersionID + "/app/a.txt"
		cases := make([]struct{ name, arg string }, 0, len(spellings)*2+2)
		for _, sp := range spellings {
			cases = append(cases, struct{ name, arg string }{sp.name, sp.prefix + rel})
			cases = append(cases, struct{ name, arg string }{sp.name + "-reenter", sp.prefix + "versions/../" + rel})
		}
		cases = append(cases,
			struct{ name, arg string }{"at-triple-slash", "@output///" + rel},
			struct{ name, arg string }{"abs-dot", outputDir + "/./" + rel},
			struct{ name, arg string }{"abs-double-slash", outputDir + "//" + rel},
		)
		for _, tc := range cases {
			argv, cleanup, err := sourcerelations.StageExternalVersionArgs(ctx, allowAll, authCtx, []string{"cat", tc.arg})
			testutil.FailErr(t, "stage ordinary "+tc.name, err)
			data, readErr := os.ReadFile(argv[1])
			cleanup()
			testutil.FailErr(t, "read staged "+tc.name, readErr)
			if string(data) != "plain-a\n" {
				t.Fatalf("%s staged content = %q, want %q", tc.name, string(data), "plain-a\n")
			}
		}
	})
}

func TestStageExternalVersionArgsReservedAndExactNames(t *testing.T) {
	store, _, outputDir, tctx := newLedgerFixture(t)
	ctx := t.Context()
	at := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

	testutil.FailErr(t, "record a.txt", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "a.txt", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1",
		Op:             api.SourceChangeOpCreate,
		Origin:         api.SourceChangeOriginUser,
		SessionID:      "s1",
		Turn:           1,
		After:          []byte("plain-a\n"),
		TS:             at,
	}))
	vPlain, err := store.History.ResolveHead(ctx, "p1", sourcebranch.Trunk, "r1", "a.txt")
	testutil.FailErr(t, "resolve a.txt", err)

	testutil.FailErr(t, "record trailing-space file", store.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "b.txt ", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      "p1",
		Op:             api.SourceChangeOpCreate,
		Origin:         api.SourceChangeOriginUser,
		SessionID:      "s1",
		Turn:           1,
		After:          []byte("spaced-b\n"),
		TS:             at.Add(time.Second),
	}))
	vSpaced, err := store.History.ResolveHead(ctx, "p1", sourcebranch.Trunk, "r1", "b.txt ")
	testutil.FailErr(t, "resolve b.txt ", err)

	allowAll := staticBoundary{profileOK: true, rulesOK: true, reach: recordrelations.Reach{Kinds: recordrelations.AllKinds()}}
	authCtx := allowAll.context(tctx)

	t.Run("reserved versions directories cannot be read even after prior materialization", func(t *testing.T) {
		// Materialize a real file under outputDir/versions/<v>/app/a.txt first,
		// as happens when an earlier read materializes a version into @output.
		auth := sourcerelations.ResolveVersionAuthority(ctx, allowAll, authCtx)
		matPath, _, err := sourcerelations.MaterializeVersionFile(ctx, authCtx, auth, outputDir, "versions/"+vPlain.VersionID+"/app/a.txt")
		testutil.FailErr(t, "materialize prior version under outputDir", err)
		if _, statErr := os.Stat(matPath); statErr != nil {
			t.Fatalf("expected prior materialized file to exist at %q: %v", matPath, statErr)
		}

		reservedRels := []string{
			"versions",
			"//versions/" + vPlain.VersionID,
			"versions/" + vPlain.VersionID,
			"versions/" + vPlain.VersionID + "/app",
		}
		for _, sp := range []struct{ name, prefix string }{
			{"at-output", "@output/"},
			{"abs-output", outputDir + "/"},
		} {
			for _, rel := range reservedRels {
				arg := sp.prefix + rel
				argv, cleanup, err := sourcerelations.StageExternalVersionArgs(ctx, allowAll, authCtx, []string{"ls", arg})
				testutil.FailErr(t, "stage reserved "+sp.name+" "+rel, err)
				if argv[1] == arg {
					cleanup()
					t.Fatalf("reserved arg %q was left untouched", arg)
				}
				if _, statErr := os.Stat(argv[1]); !os.IsNotExist(statErr) {
					cleanup()
					t.Fatalf("stat(%q) for reserved %q = %v, want os.ErrNotExist", argv[1], arg, statErr)
				}
				if _, readErr := os.ReadFile(filepath.Join(argv[1], "a.txt")); !os.IsNotExist(readErr) {
					cleanup()
					t.Fatalf("reading a.txt under reserved %q = %v, want os.ErrNotExist", arg, readErr)
				}
				cleanup()
			}
		}
	})

	t.Run("trailing space in file name is preserved verbatim", func(t *testing.T) {
		ref, ok := sourcerelations.ParseVersionPath("versions/" + vPlain.VersionID + "/app/a.txt ")
		if !ok || ref.RelPath != "a.txt " {
			t.Fatalf("ParseVersionPath trailing space = (%+v, %v), want RelPath %q", ref, ok, "a.txt ")
		}

		// Asking for "a.txt " when only "a.txt" exists must not resolve to "a.txt".
		missingArg := "@output/versions/" + vPlain.VersionID + "/app/a.txt "
		argvMissing, cleanupMissing, err := sourcerelations.StageExternalVersionArgs(ctx, allowAll, authCtx, []string{"cat", missingArg})
		testutil.FailErr(t, "stage missing trailing-space name", err)
		defer cleanupMissing()
		if argvMissing[1] == missingArg {
			t.Fatalf("valid version address %q was not rewritten to staged path", missingArg)
		}
		if !strings.HasPrefix(argvMissing[1], filepath.Clean(outputDir)+string(os.PathSeparator)) {
			t.Fatalf("staged missing path %q escaped output dir %q", argvMissing[1], outputDir)
		}
		if _, statErr := os.Stat(argvMissing[1]); !os.IsNotExist(statErr) {
			t.Fatalf("stat(%q) = %v, want os.ErrNotExist", argvMissing[1], statErr)
		}

		// Asking for "b.txt " when "b.txt " exists must stage its exact bytes.
		presentArg := "@output/versions/" + vSpaced.VersionID + "/app/b.txt "
		argvPresent, cleanupPresent, err := sourcerelations.StageExternalVersionArgs(ctx, allowAll, authCtx, []string{"cat", presentArg})
		testutil.FailErr(t, "stage present trailing-space name", err)
		data, readErr := os.ReadFile(argvPresent[1])
		cleanupPresent()
		testutil.FailErr(t, "read staged trailing-space file", readErr)
		if string(data) != "spaced-b\n" {
			t.Fatalf("staged trailing-space content = %q, want %q", string(data), "spaced-b\n")
		}
	})

	t.Run("missing version inside versions still gives nonexistent staged path", func(t *testing.T) {
		arg := "@output/versions/" + vPlain.VersionID + "/app/does-not-exist.txt"
		argv, cleanup, err := sourcerelations.StageExternalVersionArgs(ctx, allowAll, authCtx, []string{"cat", arg})
		testutil.FailErr(t, "stage missing version", err)
		defer cleanup()
		if argv[1] == arg {
			t.Fatalf("missing version address %q was not rewritten", arg)
		}
		if _, statErr := os.Stat(argv[1]); !os.IsNotExist(statErr) {
			t.Fatalf("stat(%q) = %v, want os.ErrNotExist", argv[1], statErr)
		}
	})
}
