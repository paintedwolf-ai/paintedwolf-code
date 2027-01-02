package native

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// nothingUnread is the check of a path in a session without a record of reading.
func nothingUnread(path string) sourceview.Checked {
	checked, _ := sourceview.CheckReplaced(context.Background(), tools.ToolContext{}, path)
	return checked
}

// readOnce is a session that read one content of every file.
type readOnce string

func (r readOnce) DeliveredSources(context.Context, string, string, string) ([]toolcontract.SourcePin, error) {
	return []toolcontract.SourcePin{{SHA256: textfile.SHA256([]byte(r)), Representation: toolcontract.OriginalEncodedBytes}}, nil
}

func (readOnce) DeliveredSourcePaths(context.Context, string, string, string) ([]string, error) {
	return nil, nil
}

// The picture of a view and the saved output of a command replace a whole file
// without the write tool. Text that the output goes behind stays.
func TestAWholeFileFromTheHostStopsAtAnUnreadChange(t *testing.T) {
	const read, person = "one\ntwo\n", "one\nPERSON\n"
	boundary := nativefixture.Boundary(t)
	output := func(appends bool) func(context.Context, tools.ToolContext) error {
		return func(ctx context.Context, tc tools.ToolContext) error {
			resolved, err := projectpaths.ResolveWrite(ctx, boundary, tc, "out.txt")
			if err != nil {
				return err
			}
			return commitCommandOutput(ctx, tc, resolved.EffectLocation(), strings.NewReader("new\n"), appends)
		}
	}
	for _, way := range []struct {
		name  string
		write func(context.Context, tools.ToolContext) error
		keeps bool
	}{
		{name: "view", write: func(ctx context.Context, tc tools.ToolContext) error {
			return scopedWriter(boundary, "render_view")(ctx, tc, "out.txt", []byte("new\n"))
		}},
		{name: "output", write: output(false)},
		{name: "appended output", write: output(true), keeps: true},
	} {
		t.Run(way.name, func(t *testing.T) {
			dir := t.TempDir()
			nativefixture.WriteFile(t, dir, "out.txt", person)
			tc := nativefixture.LedgerContext(dir, &nativefixture.SourceLedger{
				Heads: map[string]sourceledger.BranchHead{"r1/out.txt": {FileID: "f1", VersionID: "v2", SHA256: textfile.SHA256([]byte(person)), State: "content"}},
				FileVersions: map[string][]sourceledger.Version{"f1": {
					{ID: "v2", FileID: "f1", RootID: "r1", Path: "out.txt", ContentSHA256: textfile.SHA256([]byte(person)), Op: api.SourceChangeOpWrite, Origin: api.SourceChangeOriginUser},
					{ID: "v1", FileID: "f1", RootID: "r1", Path: "out.txt", ContentSHA256: textfile.SHA256([]byte(read)), Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginExternal},
				}},
				Versions: map[string]sourceledger.RestorableVersion{
					"v1": {ID: "v1", FileID: "f1", ProjectID: "p1", RootID: "r1", Path: "out.txt", State: "content", Content: []byte(read)},
				},
			})
			tc.Identity.SessionID, tc.Source.History.Reads = "session", readOnce(read)
			err := way.write(t.Context(), tc)
			content, readErr := os.ReadFile(filepath.Join(dir, "out.txt"))
			testutil.FailErr(t, "read the file", readErr)
			if way.keeps {
				if err != nil || string(content) != person+"new\n" {
					t.Fatalf("error %v, file %q", err, content)
				}
				return
			}
			if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.FileChangeNotRead || string(content) != person {
				t.Fatalf("error %v, file %q", err, content)
			}
		})
	}
}
