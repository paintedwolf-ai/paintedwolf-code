package bialy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/testutil"
)

const inlineFakeEngine = `#!/bin/sh
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"hello"'*) printf '{"id":%s,"engine":{"name":"fake-bialy","model":"test","device":"vulkan:0","adapter":"Fake GPU","probe_ms":10.0,"head":"turn-load"}}\n' "$id" ;;
    *) printf '{"id":%s,"error":"unknown method"}\n' "$id" ;;
  esac
done
`

func inlineFakeModel(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, f := range ShippedModel.Files {
		path := filepath.Join(dir, filepath.FromSlash(f.Path))
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "write model file", os.WriteFile(path, []byte("x"), 0o644))
	}
	testutil.FailErr(t, "write marker", os.WriteFile(filepath.Join(dir, CompleteMarker), []byte("test\n"), 0o644))
	return dir
}

func TestClientReturnsErrUnavailableWhenClosedBetweenStartAndWaiter(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell fake engine")
	}
	bin := filepath.Join(t.TempDir(), "bialy")
	testutil.FailErr(t, "write fake engine", os.WriteFile(bin, []byte(inlineFakeEngine), 0o755))
	modelDir := inlineFakeModel(t)

	for _, call := range []string{"Decide", "Rank"} {
		t.Run(call, func(t *testing.T) {
			t.Parallel()
			client := New(Config{Binary: bin, ModelDir: modelDir, ModelID: "test/model"})
			t.Cleanup(func() { _ = client.Close() })
			client.afterStartWait = func() {
				_ = client.Close()
			}
			var err error
			if call == "Decide" {
				_, err = client.Decide(t.Context(), decide.HeadTurnLoad, "s", map[string]decide.Question{
					"q": {Kind: decide.KindNoul, Instructions: "?"},
				})
			} else {
				_, _, err = client.Rank(t.Context(), decide.HeadCodeRank, "task", []string{"a"})
			}
			if !errors.Is(err, decide.ErrUnavailable) {
				t.Fatalf("%s error = %v, want ErrUnavailable", call, err)
			}
		})
	}
}

func TestClientAlreadyCanceledContextDoesNotStartEngine(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell fake engine")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "started")
	bin := filepath.Join(dir, "bialy")
	script := "#!/bin/sh\ntouch '" + marker + "'\n" + inlineFakeEngine[len("#!/bin/sh\n"):]
	testutil.FailErr(t, "write marker engine", os.WriteFile(bin, []byte(script), 0o755))
	client := New(Config{Binary: bin, ModelDir: inlineFakeModel(t), ModelID: "test/model"})
	t.Cleanup(func() { _ = client.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := client.Warm(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Warm(canceled) = %v, want context.Canceled", err)
	}
	if _, err := client.Decide(ctx, decide.HeadTurnLoad, "s", map[string]decide.Question{
		"q": {Kind: decide.KindNoul, Instructions: "?"},
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Decide(canceled) = %v, want context.Canceled", err)
	}
	if _, _, err := client.Rank(ctx, decide.HeadCodeRank, "task", []string{"a"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Rank(canceled) = %v, want context.Canceled", err)
	}
	client.mu.Lock()
	starting, started, proc := client.starting, client.started, client.proc
	client.mu.Unlock()
	if starting != nil || started || proc != nil {
		t.Fatalf("already-canceled request scheduled engine startup: starting=%v started=%v proc=%v", starting != nil, started, proc != nil)
	}
	testutil.FailErr(t, "close client", client.Close())
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("already-canceled request started the engine: stat=%v", err)
	}
}
