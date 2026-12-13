package survey

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

var implicitTextEncodings = testutil.SelfIdentifyingTextEncodings()

func TestGrepReaderDecodesSelfIdentifyingEncodings(t *testing.T) {
	t.Parallel()
	for _, encoding := range implicitTextEncodings {
		t.Run(encoding, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "notes.txt")
			data := testutil.EncodeTextFixture(t, "needle\n", encoding)
			if err := os.WriteFile(path, data, 0o644); err != nil {
				t.Fatalf("write fixture: %v", err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat fixture: %v", err)
			}
			content, binary, truncated, err := readGrepFile(context.Background(), projectpaths.NewReadSession(nativefixture.Boundary(t), nativefixture.Context(dir)), path, info)
			if err != nil || binary || truncated || string(content) != "needle\n" {
				t.Fatalf("readGrepFile = %q binary=%v truncated=%v err=%v", content, binary, truncated, err)
			}
		})
	}
}
