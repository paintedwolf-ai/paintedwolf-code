package command

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestOptionalSourceCaptureAdmitsAndReleasesMemory(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(root, "file"), []byte("source\n"), 0600))
	for _, limit := range []int64{1024, 1 << 20} {
		memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: limit, State: 1 << 20})
		testutil.FailErr(t, "memory owner", err)
		run := &programRun{memory: memory, tc: tools.ToolContext{Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}}}}}
		pin := toolcontract.SourcePin{SourceID: "disk:r1/file", Representation: toolcontract.OriginalEncodedBytes, EndByte: 7}
		path, captured, release, ok := loadCapturedSourceForPin(t.Context(), run, pin, 7)
		if limit == 1024 {
			if ok || captured != nil || release != nil || memory.InUse().Working != 0 {
				t.Fatalf("unadmitted capture=%q %q %v memory=%+v", path, captured, ok, memory.InUse())
			}
			continue
		}
		if !ok || path != "file" || string(captured) != "source\n" || memory.InUse().Working == 0 {
			t.Fatalf("admitted capture=%q %q %v memory=%+v", path, captured, ok, memory.InUse())
		}
		release()
		if memory.InUse().Working != 0 {
			t.Fatalf("capture lease leaked %+v", memory.InUse())
		}
		pin.Representation = toolcontract.LogicalUTF8LF
		testutil.FailErr(t, "seed unsupported text", os.WriteFile(filepath.Join(root, "file"), []byte{0xff}, 0600))
		if _, _, _, ok := loadCapturedSourceForPin(t.Context(), run, pin, 1); ok || memory.InUse().Working != 0 {
			t.Fatal("failed decoding retained capture memory or granted credit")
		}
	}
}

func TestOptionalSourceCaptureReadsWorkerBytes(t *testing.T) {
	root, branch := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "seed project source", os.WriteFile(filepath.Join(root, "file"), []byte("project\n"), 0600))
	testutil.FailErr(t, "seed worker source", os.WriteFile(filepath.Join(branch, "file"), []byte("worker\n"), 0600))
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 1 << 20})
	testutil.FailErr(t, "memory owner", err)
	run := &programRun{memory: memory, tc: tools.ToolContext{Source: tools.InvocationSource{
		Roots: []projectroot.RootRef{{ID: "r1", Path: root, IsPrimary: true}}, WorkerBranchRoot: branch,
	}}}
	pin := toolcontract.SourcePin{SourceID: "disk:worker-branch/file", Representation: toolcontract.OriginalEncodedBytes, EndByte: 7}
	path, captured, release, ok := loadCapturedSourceForPin(t.Context(), run, pin, 7)
	if !ok {
		t.Fatal("worker source capture unavailable")
	}
	release()
	if path != "file" || string(captured) != "worker\n" || memory.InUse().Working != 0 {
		t.Fatalf("worker capture = %q %q, memory = %+v", path, captured, memory.InUse())
	}
}

type noopProgramProvenance struct{}

func (noopProgramProvenance) BeginProgramPublication(context.Context, string, string) error {
	return nil
}

func (noopProgramProvenance) StageProgramPublication(context.Context, evidence.ProgramProvenanceTarget, evidence.ProgramHTTPProvenance) error {
	return nil
}

func (noopProgramProvenance) CommitProgramPublication(context.Context, string, string) error {
	return nil
}

func (noopProgramProvenance) MarkProgramPublicationMaterialized(context.Context, string, string) error {
	return nil
}

func (noopProgramProvenance) ListRecoverableProgramPublications(context.Context, string, int) ([]evidence.ProgramPublicationKey, error) {
	return nil, nil
}

func (noopProgramProvenance) ExternalCustodyURLsForPaths(context.Context, string, string, []string) ([]string, error) {
	return nil, nil
}

func TestBeginProgramRedactedSourceClearsSourceExact(t *testing.T) {
	db := testdbfixture.Open(t, "source-redaction.db")
	testdbseed.InsertSession(t, db, "sess-redacted", testdbseed.DefaultProjectID)
	recorder := invocation.NewSQLRecorder(db)
	rawToken := "PW_SYNTH_SECRET_ABCDEF123456"
	matcher := &secretmatch.Matcher{}
	fp, err := secretmatch.NewFingerprinter(bytes.Repeat([]byte{7}, 32))
	testutil.FailErr(t, "fingerprinter", err)
	matcher.SetFingerprinter(fp)
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{
			Name:           "token",
			Secret:         rawToken,
			RuleID:         secretmatch.ManagedRuleID,
			Title:          secretmatch.ManagedRuleTitle,
			Source:         secretmatch.SourceRememberedMatch,
			NonDisclosable: true,
		}}
	})
	blobs := blobstore.Store{Root: t.TempDir()}
	runtime := &ProgramRuntime{
		Recorder:   recorder,
		Blobs:      blobs,
		Projector:  captureprojection.New(matcher, nil),
		Provenance: noopProgramProvenance{},
	}

	source := "echo " + rawToken
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 32 << 20, State: 64 << 20})
	testutil.FailErr(t, "program memory", err)
	parsed, lease, err := parseProgram(t.Context(), memory, "command", source)
	testutil.FailErr(t, "parse program", err)
	defer func() { _ = parsed.Close() }()
	defer lease.Close()

	contract, ok := toolcontract.Lookup("command")
	if !ok {
		t.Fatal("command contract missing")
	}
	parentReceipt, err := recorder.Begin(t.Context(), invocation.Start{
		ProjectID:  testdbseed.DefaultProjectID,
		SessionID:  "sess-redacted",
		ToolCallID: "call-redacted",
		ToolName:   "command",
		Args:       map[string]any{"command": source},
		Contract:   contract,
	})
	testutil.FailErr(t, "begin parent invocation", err)

	run := &programRun{
		source:        source,
		memory:        memory,
		parentReceipt: parentReceipt.ID,
		tc:            tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "sess-redacted", ToolCallID: "call-redacted"}},
	}
	run.root.Identity = toolcontract.ExecutionIdentity{
		ProgramID:   "prog-redacted",
		ExecutionID: "exec-root",
	}

	outputs, err := invocation.NewProgramOutputRetention(t.Context(), recorder, blobs, "sess-redacted", runtime.sessionResources("sess-redacted"))
	testutil.FailErr(t, "new program output retention", err)
	testutil.FailErr(t, "restore output retention", outputs.Restore(t.Context()))
	defer func() { _ = outputs.Close(t.Context()) }()

	screening := captureprojection.StreamOptions{
		WorkingMemory: memory,
		Bounds: secretmatch.StreamBounds{
			InputBytes:   invocation.MaximumProgramInputBytes,
			OutputBytes:  invocation.MaximumProgramInputBytes,
			MemoryBytes:  32 << 20,
			DetectorWork: 1 << 30,
		},
	}
	err = runtime.beginProgram(t.Context(), run, outputs, lease.Plan, captureprojection.Scope{SessionID: "sess-redacted"}, screening)
	testutil.FailErr(t, "beginProgram with secret-bearing command source", err)

	var sourceExact int
	err = db.QueryRowContext(t.Context(), `SELECT source_exact FROM invocation_programs WHERE id = ?`, "prog-redacted").Scan(&sourceExact)
	testutil.FailErr(t, "query source_exact", err)
	if sourceExact != 0 {
		t.Fatalf("expected source_exact=0 for redacted command source, got %d", sourceExact)
	}

	var redacted int
	var preview string
	err = db.QueryRowContext(t.Context(), `SELECT redacted, preview FROM invocation_program_outputs WHERE program_id = ? AND stream = 'source'`, "prog-redacted").Scan(&redacted, &preview)
	testutil.FailErr(t, "query source output", err)
	if redacted != 1 {
		t.Fatalf("expected redacted=1 for command source output, got %d", redacted)
	}
	if strings.Contains(preview, rawToken) {
		t.Fatalf("raw secret leaked into durable source preview: %q", preview)
	}
}

func TestCollectBoundedAreaReadControlsAndDeliveredRange(t *testing.T) {
	ctx := context.Background()
	// Warm Go grammar once before timing producer work.
	_ = repomap.TagsFromBytes(ctx, "warm.go", []byte("package warm\nfunc w() {}\n"))

	root := t.TempDir()
	outside := t.TempDir()
	sub := filepath.Join(root, "pkg")
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(sub, 0o755))

	// Positive controls: permitted neighbor + regular README.md at root.
	goSrc := []byte("package pkg\n\nfunc Alpha() {\n\tprintln(1)\n}\n\n// gap\n\nfunc Beta() {\n\tprintln(2)\n}\n")
	testutil.FailErr(t, "write target.go", os.WriteFile(filepath.Join(sub, "target.go"), goSrc, 0o644))
	testutil.FailErr(t, "write helper.go", os.WriteFile(filepath.Join(sub, "helper.go"), []byte("package pkg\n"), 0o644))
	testutil.FailErr(t, "write README.md", os.WriteFile(filepath.Join(root, "README.md"), []byte("# root guide\n"), 0o644))

	// Negative controls: denied path, hidden .env, symlinked neighbor, symlinked guide.
	deniedPath := filepath.Join(sub, "secret.go")
	testutil.FailErr(t, "write secret.go", os.WriteFile(deniedPath, []byte("package pkg\n"), 0o600))
	testutil.FailErr(t, "write .env", os.WriteFile(filepath.Join(sub, ".env"), []byte("SECRET=1\n"), 0o600))
	outsideTarget := filepath.Join(outside, "ext.go")
	testutil.FailErr(t, "write outside", os.WriteFile(outsideTarget, []byte("package ext\n"), 0o644))
	testutil.FailErr(t, "symlink neighbor", os.Symlink(outsideTarget, filepath.Join(sub, "link.go")))
	testutil.FailErr(t, "symlink guide", os.Symlink(outsideTarget, filepath.Join(sub, "README.md")))

	allowRead := func(_ context.Context, abs string, _ bool) (bool, error) {
		return filepath.Clean(abs) != filepath.Clean(deniedPath), nil
	}

	area, _ := collectBoundedAreaRead(ctx, areaReadInput{
		rootID:            "r1",
		viewRoot:          root,
		viewID:            "primary",
		dirRel:            "pkg",
		fileRel:           "pkg/target.go",
		revision:          "rev1",
		firstLine:         1,
		lastLine:          5,
		captured:          goSrc,
		allowDiskMetadata: true,
		allowRead:         allowRead,
	})

	// Positive controls must be present.
	if area.directory.Files != 2 || !slices.Contains(area.directory.SampleNames, "helper.go") || !slices.Contains(area.directory.SampleNames, "target.go") {
		t.Fatalf("positive controls missing: files=%d SampleNames=%v", area.directory.Files, area.directory.SampleNames)
	}
	if len(area.directory.NearestGuides) != 1 || area.directory.NearestGuides[0] != "README.md" {
		t.Fatalf("NearestGuides = %v, want [README.md] (symlinked pkg/README.md must be excluded)", area.directory.NearestGuides)
	}

	// Negative controls must be excluded.
	for _, forbidden := range []string{"secret.go", ".env", "link.go", "README.md"} {
		if slices.Contains(area.directory.SampleNames, forbidden) {
			t.Fatalf("forbidden entry %q leaked into SampleNames: %v", forbidden, area.directory.SampleNames)
		}
	}

	// Overlay isolation: allowDiskMetadata=false must never mix live disk metadata into an overlay
	// and must leave the counts unknown, so that rendering omits them instead of printing 0 files.
	overlayArea, _ := collectBoundedAreaRead(ctx, areaReadInput{
		rootID:            "r1",
		viewRoot:          root,
		viewID:            "overlay-branch",
		dirRel:            "pkg",
		fileRel:           "pkg/target.go",
		revision:          "rev1",
		firstLine:         1,
		lastLine:          5,
		captured:          goSrc,
		allowDiskMetadata: false,
		allowRead:         allowRead,
	})
	if overlayArea.directory.Known || overlayArea.directory.Files != 0 || overlayArea.directory.Dirs != 0 || len(overlayArea.directory.SampleNames) != 0 || len(overlayArea.directory.NearestGuides) != 0 {
		t.Fatalf("overlay mixed live disk metadata: %+v", overlayArea)
	}

	// Ancestor symlink rejection: a symlinked ancestor directory must never disclose
	// outside neighbors or ancestor guides.
	outsideNested := filepath.Join(outside, "nested", "sub")
	testutil.FailErr(t, "mkdir outside nested", os.MkdirAll(outsideNested, 0o755))
	testutil.FailErr(t, "write outside guide", os.WriteFile(filepath.Join(outside, "nested", "README.md"), []byte("# outside\n"), 0o644))
	testutil.FailErr(t, "write outside file", os.WriteFile(filepath.Join(outsideNested, "leaked.go"), []byte("package sub\n"), 0o644))
	testutil.FailErr(t, "symlink ancestor", os.Symlink(filepath.Join(outside, "nested"), filepath.Join(root, "esc")))
	escArea, _ := collectBoundedAreaRead(ctx, areaReadInput{
		rootID: "r1", viewRoot: root, viewID: "primary", dirRel: "esc/sub", fileRel: "esc/sub/leaked.go",
		revision: "rev-esc", firstLine: 1, lastLine: 1, captured: []byte("package sub\n"), allowDiskMetadata: true, allowRead: allowRead,
	})
	if escArea.directory.Known || escArea.directory.Files != 0 || len(escArea.directory.SampleNames) != 0 || len(escArea.directory.NearestGuides) != 0 {
		t.Fatalf("ancestor symlink leaked outside metadata: %+v", escArea)
	}
}

func TestCollectBoundedAreaReadTruncationAbove256Siblings(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	sub := filepath.Join(root, "big")
	testutil.FailErr(t, "mkdir big", os.MkdirAll(sub, 0o755))

	goSrc := []byte("package big\nfunc Run() {}\n")
	for i := 0; i < 260; i++ {
		name := fmt.Sprintf("f%03d.go", i)
		testutil.FailErr(t, "write sibling", os.WriteFile(filepath.Join(sub, name), goSrc, 0o644))
	}

	area, _ := collectBoundedAreaRead(ctx, areaReadInput{
		rootID:            "r1",
		viewRoot:          root,
		viewID:            "primary",
		dirRel:            "big",
		fileRel:           "big/f000.go",
		revision:          "rev1",
		firstLine:         1,
		lastLine:          2,
		captured:          goSrc,
		allowDiskMetadata: true,
	})
	if !area.directory.Truncated {
		t.Fatalf("expected CountsTruncated=true for >256 siblings, got %+v", area)
	}
	if area.directory.Files > maxAreaDirEntries {
		t.Fatalf("files exceeded bound %d: %d", maxAreaDirEntries, area.directory.Files)
	}
}

// prepareInTurn announces the turn first, as the prompt loop does.
func prepareInTurn(ctx context.Context, svc *sourcenav.Service, in sourcenav.EvaluateInput) (sourcenav.PendingNote, bool) {
	if in.EnabledPolicies == nil {
		in.EnabledPolicies = map[string]bool{sourcenav.PolicyReadContext: true, sourcenav.PolicyAreaContext: true}
	}
	svc.BeginTurn(in.SessionID, in.TurnID)
	return svc.Prepare(ctx, in)
}

func TestRecordSourceNavReadDeliveryPassesPolicyContext(t *testing.T) {
	synctest.Test(t, checkRecordSourceNavReadDeliveryPassesPolicyContext)
}

func checkRecordSourceNavReadDeliveryPassesPolicyContext(t *testing.T) {
	ctx := context.Background()
	_ = repomap.TagsFromBytes(ctx, "warm.go", []byte("package warm\nfunc w() {}\n"))

	root := t.TempDir()
	sub := filepath.Join(root, "pkg")
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(sub, 0o755))

	src := []byte("package pkg\n\nfunc Alpha() {}\n\nfunc Beta() {}\n")
	targetPath := filepath.Join(sub, "target.go")
	helperPath := filepath.Join(sub, "helper.go")
	secretPath := filepath.Join(sub, "secret.go")
	readmePath := filepath.Join(root, "README.md")
	testutil.FailErr(t, "write target.go", os.WriteFile(targetPath, src, 0o644))
	testutil.FailErr(t, "write helper.go", os.WriteFile(helperPath, []byte("package pkg\n"), 0o644))
	testutil.FailErr(t, "write secret.go", os.WriteFile(secretPath, []byte("package pkg\n"), 0o600))
	testutil.FailErr(t, "write README.md", os.WriteFile(readmePath, []byte("# guide\n"), 0o644))

	policyChecked := false
	policyCtx := tools.WithAgentPolicy(ctx, func(_ context.Context, targets []agentpolicy.Target) error {
		policyChecked = true
		for _, tgt := range targets {
			if filepath.Clean(tgt.Path) == filepath.Clean(secretPath) {
				return &toolrejection.ToolReject{Code: policycode.PolicyContextChanged}
			}
		}
		return nil
	})

	sum := sha256.Sum256(src)
	pin := toolcontract.SourcePin{
		SourceID:       "disk:r1/pkg/target.go",
		Revision:       "rev-1",
		Representation: toolcontract.UTF8SourceBytes,
		SHA256:         hex.EncodeToString(sum[:]),
		EndByte:        int64(len(src)),
	}
	delivered := []byte("package pkg\n\nfunc Alpha() {}\n")
	mapping := toolcontract.StreamSourceMapping{
		Source:          pin,
		SourceStartByte: 0,
		SourceEndByte:   int64(len(delivered)),
		OutputStartByte: 0,
		OutputEndByte:   int64(len(delivered)),
	}
	obs, err := evidence.ConfirmDeliveredSource("pkg/target.go", pin, src, delivered, mapping, "resp-1", "del-1")
	testutil.FailErr(t, "confirm delivered source", err)

	out := &tools.ToolInvocationOut{}
	run := &programRun{
		tc: tools.ToolContext{
			Source: tools.InvocationSource{
				Roots:        []projectroot.RootRef{{ID: "r1", Path: root}},
				ActiveRootID: "r1",
			},
			Effects: tools.InvocationEffects{Out: out},
		},
	}

	recordSourceNavReadDelivery(policyCtx, run, pin, src, obs)
	if len(out.Facts.SourceNav.AreaReads) != 1 {
		t.Fatalf("expected 1 AreaRead, got %d", len(out.Facts.SourceNav.AreaReads))
	}
	ar := out.Facts.SourceNav.AreaReads[0]
	if policyChecked {
		t.Fatal("the directory was listed before a note was about it")
	}
	// The note is decided under another context. The read's own rules still apply.
	directory := ar.Directory(ctx)
	if !policyChecked || !directory.Known || directory.Files != 2 {
		t.Fatalf("expected 2 files (excluding secret.go) under the read's policy, got %+v", directory)
	}
	if slices.Contains(directory.SampleNames, "secret.go") || !slices.Contains(directory.SampleNames, "helper.go") {
		t.Fatalf("policy filtering mismatch in SampleNames: %v", directory.SampleNames)
	}
	if !slices.Equal(directory.NearestGuides, []string{"README.md"}) {
		t.Fatalf("NearestGuides = %v, want [README.md]", directory.NearestGuides)
	}
}

// A parse may outlast the call that wanted it. The call leaves at once, keeps
// the span it delivered, and nothing the parse does later reaches it.
func TestDeliveredParseNeverOutlastsItsCall(t *testing.T) {
	for _, end := range []string{"canceled", "panicked", "returned"} {
		t.Run(end, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				release := make(chan struct{})
				capture := []byte("alpha")
				in := areaReadInput{rootID: "r", viewID: "v", fileRel: "a.go", revision: "one", firstLine: 2, lastLine: 3, captured: capture}
				units := &guidance.SourceNavParsedUnits{RootID: "r", ViewID: "v", Path: "a.go", Revision: "one"}
				var nav guidance.SourceNavObservation
				source, parsed := deliveredParse(ctx, &nav, in, func(_ context.Context, own areaReadInput) *guidance.SourceNavParsedUnits {
					switch end {
					case "canceled":
						cancel()
						<-release
						if string(own.captured) != "alpha" {
							t.Error("the parse read bytes its call had released")
						}
					case "panicked":
						panic("optional analysis failure")
					}
					return units
				})
				if (parsed == units) != (end == "returned") || (source != nil) != (end == "returned") {
					t.Fatalf("%s parse gave %v, %q", end, parsed, source)
				}
				capture[0] = 'X'
				close(release)
				synctest.Wait()
				if _, cached, _ := nav.LookupReadCache("r", "v", "a.go", "one"); (cached != nil) != (end == "returned") {
					t.Fatalf("%s parse left %v in the invocation", end, cached)
				}
			})
		})
	}
}

// An invocation parses each revision once and a bounded amount in all. Beyond
// it a read is still recorded, so the lines count as delivered.
func TestInvocationParsesABoundedAmount(t *testing.T) {
	source := []byte("package demo\n\nfunc Alpha() {}\n//" + strings.Repeat("x", sourcenav.MaxRevisionBytes/2))
	var nav guidance.SourceNavObservation
	const files = 12
	for range 2 {
		for i := range files {
			recordObservedRead(t.Context(), &nav, areaReadInput{
				rootID: "r", viewID: "v", fileRel: fmt.Sprintf("f%02d.go", i), dirRel: ".", revision: "one", firstLine: 1, lastLine: 3, captured: source,
			}, true)
		}
	}
	want := sourcenav.MaxInvocationParseBytes / len(source)
	parsed := make(map[string]bool)
	for i, read := range nav.Reads {
		if read.FirstLine != 1 || read.LastLine != 3 || (read.ParsedUnits != nil) != (read.SourceBytes != nil) {
			t.Fatalf("read %d lost its span or half of its parse: %+v", i, read)
		}
		if read.ParsedUnits != nil {
			parsed[read.Path] = true
		}
	}
	if want >= files || len(nav.Reads) != 2*files || len(parsed) != want || nav.ParsedBytes() != want*len(source) {
		t.Fatalf("parsed %d of %d files (%d bytes), want %d", len(parsed), files, nav.ParsedBytes(), want)
	}
}

func TestRecordSourceNavReadDeliveryReusesParseAndSkipsWhenDisabled(t *testing.T) {
	// Shared grammar tables are initialized outside the virtual clock.
	_ = repomap.TagsFromBytes(t.Context(), "warm.go", []byte("package warm\nfunc W() {}\n"))
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		root := t.TempDir()
		var b strings.Builder
		b.WriteString("package demo\n\nfunc Alpha() {\n")
		for i := 1; i <= 20; i++ {
			b.WriteString("\tprintln(1)\n")
		}
		b.WriteString("}\nfunc (d Demo) Alpha() {}\n")
		src := []byte(b.String())
		srcPath := filepath.Join(root, "alpha.go")
		testutil.FailErr(t, "write alpha.go", os.WriteFile(srcPath, src, 0o600))

		sum := sha256.Sum256(src)
		pin := toolcontract.SourcePin{
			SourceID:       "disk:r1/alpha.go",
			Revision:       "rev-alpha",
			Representation: toolcontract.UTF8SourceBytes,
			SHA256:         hex.EncodeToString(sum[:]),
			EndByte:        int64(len(src)),
		}
		offset := bytes.Index(src, []byte("func Alpha()"))
		delivered := []byte("func Alpha() {\n\tprintln(1)\n\tprintln(1)\n")
		mapping := toolcontract.StreamSourceMapping{
			Source:          pin,
			SourceStartByte: int64(offset),
			SourceEndByte:   int64(offset + len(delivered)),
			OutputStartByte: 0,
			OutputEndByte:   int64(len(delivered)),
		}
		obs, err := evidence.ConfirmDeliveredSource("alpha.go", pin, src, delivered, mapping, "resp-1", "del-1")
		testutil.FailErr(t, "confirm delivered source", err)

		out := &tools.ToolInvocationOut{}
		run := &programRun{
			tc: tools.ToolContext{
				Source: tools.InvocationSource{
					Roots:        []projectroot.RootRef{{ID: "r1", Path: root}},
					ActiveRootID: "r1",
				},
				Effects: tools.InvocationEffects{Out: out},
			},
		}

		recordSourceNavReadDelivery(ctx, run, pin, src, obs)
		if len(out.Facts.SourceNav.Reads) != 1 || out.Facts.SourceNav.Reads[0].ParsedUnits == nil {
			t.Fatalf("expected captured read with ParsedUnits, got %+v", out.Facts.SourceNav.Reads)
		}
		firstParsed := out.Facts.SourceNav.Reads[0].ParsedUnits

		// Second delivery of the same file revision in the same invocation reuses
		// both ParsedUnits and the shared SourceBytes slice without another full copy.
		recordSourceNavReadDelivery(ctx, run, pin, src, obs)
		if len(out.Facts.SourceNav.Reads) != 2 || out.Facts.SourceNav.Reads[1].ParsedUnits != firstParsed {
			t.Fatalf("expected second delivery to reuse ParsedUnits pointer")
		}
		if &out.Facts.SourceNav.Reads[0].SourceBytes[0] != &out.Facts.SourceNav.Reads[1].SourceBytes[0] {
			t.Fatalf("expected repeated window to share SourceBytes backing slice")
		}

		time.Sleep(time.Hour)
		svc := sourcenav.NewService(nil)
		cand, ok := prepareInTurn(ctx, svc, sourcenav.EvaluateInput{
			SessionID:   "s-e2e",
			TurnID:      "t1",
			CallerID:    "coordinator",
			Observation: out.Facts.SourceNav,
		})
		if !ok || !cand.HasNote() || cand.Note.Policy != sourcenav.PolicyReadContext {
			t.Fatalf("expected SOURCE_READ_CONTEXT from captured parse, got ok=%v cand=%+v", ok, cand)
		}

		// When all optional SOURCE_* policies are disabled, optional directory and
		// parsing work must be skipped completely.
		policyChecked := false
		policyCtx := tools.WithAgentPolicy(ctx, func(_ context.Context, _ []agentpolicy.Target) error {
			policyChecked = true
			return nil
		})
		disabledOut := &tools.ToolInvocationOut{}
		disabledRun := &programRun{tc: run.tc}
		disabledRun.tc.Host.SourceNavDisabled = true
		disabledRun.tc.Effects.Out = disabledOut
		recordSourceNavReadDelivery(policyCtx, disabledRun, pin, src, obs)
		if policyChecked {
			t.Fatalf("expected SourceNavDisabled to skip optional directory policy checks")
		}
		if !disabledOut.Facts.SourceNav.Empty() {
			t.Fatalf("expected no optional navigation work when disabled, got %+v", disabledOut.Facts.SourceNav)
		}
	})
}

func TestRecordSourceNavReadDeliveryCachesNoUnits(t *testing.T) {
	t.Parallel()
	synctest.Test(t, checkRecordSourceNavReadDeliveryCachesNoUnits)
}

func checkRecordSourceNavReadDeliveryCachesNoUnits(t *testing.T) {

	ctx := t.Context()
	root := t.TempDir()
	emptySrc := []byte("package empty\n\n// comment only\n")
	testutil.FailErr(t, "write empty.go", os.WriteFile(filepath.Join(root, "empty.go"), emptySrc, 0o600))

	makeDelivery := func(rel string, raw []byte) (toolcontract.SourcePin, evidence.DeliveredSourceObservation) {
		sum := sha256.Sum256(raw)
		pin := toolcontract.SourcePin{
			SourceID:       "disk:r1/" + rel,
			Revision:       "rev-" + rel,
			Representation: toolcontract.UTF8SourceBytes,
			SHA256:         hex.EncodeToString(sum[:]),
			EndByte:        int64(len(raw)),
		}
		mapping := toolcontract.StreamSourceMapping{
			Source: pin, SourceStartByte: 0, SourceEndByte: int64(len(raw)),
			OutputStartByte: 0, OutputEndByte: int64(len(raw)),
		}
		obs, err := evidence.ConfirmDeliveredSource(rel, pin, raw, raw, mapping, "resp-1", "del-"+rel)
		testutil.FailErr(t, "confirm delivered "+rel, err)
		return pin, obs
	}

	emptyPin, emptyObs := makeDelivery("empty.go", emptySrc)

	out := &tools.ToolInvocationOut{}
	run := &programRun{
		tc: tools.ToolContext{
			Source: tools.InvocationSource{
				Roots:        []projectroot.RootRef{{ID: "r1", Path: root}},
				ActiveRootID: "r1",
			},
			Effects: tools.InvocationEffects{Out: out},
		},
	}

	_ = repomap.TagsFromBytes(ctx, "warm.go", []byte("package warm\nfunc W() {}\n"))

	// No-unit file caches a non-nil empty ParsedUnits and reuses it on repeat delivery.
	recordSourceNavReadDelivery(ctx, run, emptyPin, emptySrc, emptyObs)
	if len(out.Facts.SourceNav.Reads) != 1 || out.Facts.SourceNav.Reads[0].ParsedUnits == nil {
		t.Fatalf("expected non-nil empty ParsedUnits on no-unit file, got %+v", out.Facts.SourceNav.Reads)
	}
	if len(out.Facts.SourceNav.Reads[0].ParsedUnits.Units) != 0 {
		t.Fatalf("expected 0 units for comment-only file, got %+v", out.Facts.SourceNav.Reads[0].ParsedUnits.Units)
	}
	firstEmptyParsed := out.Facts.SourceNav.Reads[0].ParsedUnits
	recordSourceNavReadDelivery(ctx, run, emptyPin, emptySrc, emptyObs)
	if len(out.Facts.SourceNav.Reads) != 2 || out.Facts.SourceNav.Reads[1].ParsedUnits != firstEmptyParsed {
		t.Fatalf("expected repeat no-unit delivery to reuse cached ParsedUnits")
	}
}

type listedAreaRead struct {
	guidance.SourceNavAreaRead
	directory guidance.SourceNavDirectory
}

func collectBoundedAreaRead(ctx context.Context, in areaReadInput) (listedAreaRead, *guidance.SourceNavParsedUnits) {
	var nav guidance.SourceNavObservation
	recordObservedRead(ctx, &nav, in, true)
	area := listedAreaRead{SourceNavAreaRead: nav.AreaReads[0]}
	if area.Directory != nil {
		area.directory = area.Directory(ctx)
	}
	return area, nav.Reads[0].ParsedUnits
}

// Wherever a check goes unanswered, a listing says nothing about the folder
// instead of a count that is too low or a guide left out.
func TestAnAreaListingIsWholeOrEmpty(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const files = 3
	for _, name := range []string{"pkg/a.txt", "pkg/b.txt", "pkg/README.md", "AGENTS.md"} {
		path := filepath.Join(root, name)
		testutil.FailErr(t, "make folder", os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "write file", os.WriteFile(path, []byte("text\n"), 0o600))
	}
	for name, unanswered := range map[string]func(cancel func()) error{
		"call ends":    func(cancel func()) error { cancel(); return context.Canceled },
		"check failed": func(func()) error { return errors.New("the policy could not be read") },
	} {
		t.Run(name, func(t *testing.T) {
			list := func(stopAt int) (guidance.SourceNavDirectory, int) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				checks := 0
				return directoryListing(t.Context(), areaReadInput{viewRoot: root, dirRel: "pkg", allowDiskMetadata: true,
					allowRead: func(context.Context, string, bool) (bool, error) {
						if checks++; checks == stopAt {
							return false, unanswered(cancel)
						}
						return true, nil
					}})(ctx), checks
			}
			whole, checks := list(0)
			if !whole.Known || whole.Files != files || !slices.Equal(whole.NearestGuides, []string{"pkg/README.md", "AGENTS.md"}) {
				t.Fatalf("whole listing = %+v", whole)
			}
			for stopAt := 1; stopAt <= checks; stopAt++ {
				if got, _ := list(stopAt); !reflect.DeepEqual(got, guidance.SourceNavDirectory{}) {
					t.Fatalf("check %d of %d went unanswered: %+v", stopAt, checks, got)
				}
			}
		})
	}
}

func TestRecordSourceNavReadDeliveryPreservesAreaContextForSmallDirArmBAndNestedUnit(t *testing.T) {
	t.Parallel()
	synctest.Test(t, checkRecordSourceNavReadDeliveryPreservesAreaContextForSmallDirArmBAndNestedUnit)
}

func checkRecordSourceNavReadDeliveryPreservesAreaContextForSmallDirArmBAndNestedUnit(t *testing.T) {

	ctx := t.Context()
	root := t.TempDir()
	pkgDir := filepath.Join(root, "pkg")
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(pkgDir, 0o755))
	// Inner spans lines 6–9, including the blank line before Next.
	mdSrc := []byte("# Doc\n\n## Outer\nIntro.\n\n### Inner\nLine 1.\nLine 2.\n\n### Next\nMore outer lines.\nLine A.\nLine B.\n")
	testutil.FailErr(t, "write doc.md", os.WriteFile(filepath.Join(pkgDir, "doc.md"), mdSrc, 0o600))
	testutil.FailErr(t, "write sibling.md", os.WriteFile(filepath.Join(pkgDir, "sibling.md"), []byte("# sib\n"), 0o600))

	sum := sha256.Sum256(mdSrc)
	pin := toolcontract.SourcePin{
		SourceID:       "disk:r1/pkg/doc.md",
		Revision:       "rev-nested",
		Representation: toolcontract.UTF8SourceBytes,
		SHA256:         hex.EncodeToString(sum[:]),
		EndByte:        int64(len(mdSrc)),
	}
	innerOff := bytes.Index(mdSrc, []byte("### Inner"))
	innerDelivered := []byte("### Inner\nLine 1.\nLine 2.\n\n")
	innerMap := toolcontract.StreamSourceMapping{
		Source: pin, SourceStartByte: int64(innerOff), SourceEndByte: int64(innerOff + len(innerDelivered)),
		OutputStartByte: 0, OutputEndByte: int64(len(innerDelivered)),
	}
	innerObs, err := evidence.ConfirmDeliveredSource("pkg/doc.md", pin, mdSrc, innerDelivered, innerMap, "resp-1", "del-inner")
	testutil.FailErr(t, "confirm inner", err)

	runCapture := func(obs evidence.DeliveredSourceObservation) guidance.SourceNavObservation {
		out := &tools.ToolInvocationOut{}
		run := &programRun{
			tc: tools.ToolContext{
				Source: tools.InvocationSource{
					Roots:        []projectroot.RootRef{{ID: "r1", Path: root}},
					ActiveRootID: "r1",
				},
				Effects: tools.InvocationEffects{Out: out},
			},
		}
		recordSourceNavReadDelivery(ctx, run, pin, mdSrc, obs)
		return out.Facts.SourceNav
	}

	// 1. Complete inner unit nested in a larger outer section preserves AreaReads and delivers SOURCE_AREA_CONTEXT.
	nestedNav := runCapture(innerObs)
	if len(nestedNav.AreaReads) == 0 {
		t.Fatalf("expected AreaReads preserved for complete inner unit nested inside outer section")
	}
	svc := sourcenav.NewService(nil)
	cand, ok := prepareInTurn(ctx, svc, sourcenav.EvaluateInput{
		SessionID:   "s-nested",
		TurnID:      "t1",
		CallerID:    "coordinator",
		Observation: nestedNav,
	})
	if !ok || !cand.HasNote() || cand.Note.Policy != sourcenav.PolicyAreaContext {
		t.Fatalf("expected SOURCE_AREA_CONTEXT for complete inner unit, got ok=%v cand=%+v", ok, cand)
	}

	// 2. Arm B (SOURCE_READ_CONTEXT disabled, SOURCE_AREA_CONTEXT enabled) on a
	// partial slice inside ## Outer still preserves AreaReads and delivers SOURCE_AREA_CONTEXT.
	partOff := bytes.Index(mdSrc, []byte("## Outer"))
	partDelivered := []byte("## Outer\nIntro.\n")
	partMap := toolcontract.StreamSourceMapping{
		Source: pin, SourceStartByte: int64(partOff), SourceEndByte: int64(partOff + len(partDelivered)),
		OutputStartByte: 0, OutputEndByte: int64(len(partDelivered)),
	}
	partObs, err := evidence.ConfirmDeliveredSource("pkg/doc.md", pin, mdSrc, partDelivered, partMap, "resp-2", "del-part")
	testutil.FailErr(t, "confirm partial", err)
	armBNav := runCapture(partObs)
	if len(armBNav.AreaReads) == 0 {
		t.Fatalf("expected AreaReads preserved for Arm B partial slice")
	}
	candB, okB := prepareInTurn(ctx, svc, sourcenav.EvaluateInput{
		SessionID:       "s-arm-b",
		TurnID:          "t1",
		CallerID:        "coordinator",
		Observation:     armBNav,
		EnabledPolicies: map[string]bool{sourcenav.PolicyAreaContext: true},
	})
	if !okB || !candB.HasNote() || candB.Note.Policy != sourcenav.PolicyAreaContext {
		t.Fatalf("expected SOURCE_AREA_CONTEXT when SOURCE_READ_CONTEXT is disabled (Arm B), got ok=%v cand=%+v", okB, candB)
	}
}

func TestRecordSourceNavReadDeliverySetsInvocationIDAndPreventsDoubleMerge(t *testing.T) {
	t.Parallel()
	synctest.Test(t, checkRecordSourceNavReadDeliverySetsInvocationIDAndPreventsDoubleMerge)
}

func checkRecordSourceNavReadDeliverySetsInvocationIDAndPreventsDoubleMerge(t *testing.T) {

	ctx := t.Context()
	root := t.TempDir()
	pkgDir := filepath.Join(root, "pkg")
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(pkgDir, 0o755))
	mdSrc := []byte("# Doc\n\n## Outer\nIntro.\n\n### Inner\nLine 1.\nLine 2.\n\n### Next\nMore.\n")
	testutil.FailErr(t, "write doc.md", os.WriteFile(filepath.Join(pkgDir, "doc.md"), mdSrc, 0o600))
	testutil.FailErr(t, "write sib.md", os.WriteFile(filepath.Join(pkgDir, "sib.md"), []byte("# sib\n"), 0o600))

	sum := sha256.Sum256(mdSrc)
	pin := toolcontract.SourcePin{
		SourceID:       "disk:r1/pkg/doc.md",
		Revision:       "rev-inv-id",
		Representation: toolcontract.UTF8SourceBytes,
		SHA256:         hex.EncodeToString(sum[:]),
		EndByte:        int64(len(mdSrc)),
	}
	partOff := bytes.Index(mdSrc, []byte("## Outer"))
	partDelivered := []byte("## Outer\nIntro.\n")
	partMap := toolcontract.StreamSourceMapping{
		Source: pin, SourceStartByte: int64(partOff), SourceEndByte: int64(partOff + len(partDelivered)),
		OutputStartByte: 0, OutputEndByte: int64(len(partDelivered)),
	}
	obs, err := evidence.ConfirmDeliveredSource("pkg/doc.md", pin, mdSrc, partDelivered, partMap, "resp-1", "del-1")
	testutil.FailErr(t, "confirm delivered", err)

	captureWithID := func(invID, callID string) guidance.SourceNavObservation {
		out := &tools.ToolInvocationOut{}
		run := &programRun{
			tc: tools.ToolContext{
				Invocation: tools.Invocation{ID: invID},
				Identity:   tools.InvocationIdentity{ToolCallID: callID},
				Source: tools.InvocationSource{
					Roots:        []projectroot.RootRef{{ID: "r1", Path: root}},
					ActiveRootID: "r1",
				},
				Effects: tools.InvocationEffects{Out: out},
			},
		}
		recordSourceNavReadDelivery(ctx, run, pin, mdSrc, obs)
		return out.Facts.SourceNav
	}

	first := captureWithID("inv-1", "call-1")
	if first.InvocationID != "inv-1" {
		t.Fatalf("expected InvocationID %q, got %q", "inv-1", first.InvocationID)
	}
	if len(first.Reads) != 1 {
		t.Fatalf("expected 1 read, got reads=%d", len(first.Reads))
	}
	first.AreaReads = []guidance.SourceNavAreaRead{{RootID: "r1", ViewID: "primary", Dir: "pkg", Revision: "rev-inv-id"}}

	// Merging the same invocation's observation with itself must be idempotent
	// and never double Reads or AreaReads.
	mergedSame := first.Merge(first)
	if len(mergedSame.Reads) != len(first.Reads) ||
		len(mergedSame.AreaReads) != len(first.AreaReads) {
		t.Fatalf("same-invocation merge doubled facts: before=(reads=%d areas=%d) after=(reads=%d areas=%d)",
			len(first.Reads), len(first.AreaReads),
			len(mergedSame.Reads), len(mergedSame.AreaReads))
	}

	// Same-invocation incremental merge (e.g., compound sub-commands or
	// TakeCommitted stages) must preserve later distinct read spans and
	// distinct area reads without duplicating identical entries.
	laterSameInv := guidance.SourceNavObservation{
		InvocationID: "inv-1",
		Reads: []guidance.SourceNavReadWindow{
			first.Reads[0],
			{RootID: "r1", ViewID: "primary", Path: "pkg/doc.md", Revision: "rev-inv-id", FirstLine: 6, LastLine: 9},
		},
		AreaReads: []guidance.SourceNavAreaRead{
			first.AreaReads[0],
			{RootID: "r1", ViewID: "primary", Dir: "other", Revision: "rev-inv-id"},
		},
	}
	mergedIncremental := first.Merge(laterSameInv)
	if len(mergedIncremental.Reads) != 2 || len(mergedIncremental.AreaReads) != 2 {
		t.Fatalf("same-invocation incremental merge lost distinct facts: reads=%d areas=%d",
			len(mergedIncremental.Reads), len(mergedIncremental.AreaReads))
	}

	// Fallback to Identity.ToolCallID when Invocation.ID is empty, and distinct
	// InvocationIDs still accumulate Reads, and AreaReads.
	second := captureWithID("", "call-2")
	if second.InvocationID != "call-2" {
		t.Fatalf("expected fallback InvocationID %q, got %q", "call-2", second.InvocationID)
	}
	second.AreaReads = []guidance.SourceNavAreaRead{{RootID: "r1", ViewID: "primary", Dir: "pkg", Revision: "rev-inv-id"}}
	mergedDistinct := first.Merge(second)
	if len(mergedDistinct.Reads) != len(first.Reads)+len(second.Reads) ||
		len(mergedDistinct.AreaReads) != len(first.AreaReads)+len(second.AreaReads) {
		t.Fatalf("distinct-invocation merge did not sum: first=(%d,%d) second=(%d,%d) merged=(%d,%d)",
			len(first.Reads), len(first.AreaReads),
			len(second.Reads), len(second.AreaReads),
			len(mergedDistinct.Reads), len(mergedDistinct.AreaReads))
	}
}
