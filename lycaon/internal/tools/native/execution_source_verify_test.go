package native

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestExecutionSourceVerifyStreamsEncodedIdentityAndRefusesFalseTextPin(t *testing.T) {
	for _, encoding := range []string{textfile.UTF8, textfile.UTF8BOM, textfile.UTF16LEBOM, textfile.UTF16BEBOM} {
		f := newPinnedDiskFixture(t, nil)
		raw, err := textfile.EncodeBounded("aé😀\r\n", encoding, textfile.LimitsForRaw(1024))
		testutil.FailErr(t, "textfile.EncodeBounded failed", err)
		if err = os.WriteFile(filepath.Join(f.dir, "source"), raw, 0600); err != nil {
			testutil.FailErr(t, "write file", err)
		}
		source, err := f.revisions.CaptureSource(t.Context(), f.tctx, "source")
		testutil.FailErr(t, "f.revisions.CaptureSource failed", err)
		pin := source.Revision
		source.Close()
		if err = f.revisions.Verify(t.Context(), f.tctx, pin); err != nil {
			t.Fatalf("%s %v", encoding, err)
		}
		raw[len(raw)-1] ^= 1
		if err = os.WriteFile(filepath.Join(f.dir, "source"), raw, 0600); err != nil {
			testutil.FailErr(t, "write file", err)
		}
		var conflict *ExecutionRevisionConflict
		if err = f.revisions.Verify(t.Context(), f.tctx, pin); !errors.As(err, &conflict) {
			t.Fatalf("%s moved source verified: %v", encoding, err)
		}
	}
	f := newPinnedDiskFixture(t, map[string]string{"binary": "a\x00b"})
	captured, err := f.revisions.CaptureBytes(t.Context(), f.tctx, "binary", 1024)
	testutil.FailErr(t, "f.revisions.CaptureBytes failed", err)
	pin := captured.Revision
	captured.Close()
	pin.Representation = toolcontract.UTF8SourceBytes
	var conflict *ExecutionRevisionConflict
	if err = f.revisions.Verify(t.Context(), f.tctx, pin); !errors.As(err, &conflict) {
		t.Fatalf("binary acquired text authority: %v", err)
	}
}
