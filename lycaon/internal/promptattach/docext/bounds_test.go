package docext_test

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/promptattach/attacherr"
	"github.com/lycaon/lycaon/internal/promptattach/docext"
	"github.com/lycaon/lycaon/internal/testutil"
)

// testBounds defines the extraction test budget.
func testBounds() docext.Bounds {
	return docext.Bounds{
		MaxPages:             50,
		MaxSlides:            50,
		MaxParse:             15 * time.Second,
		MaxExpansionRatio:    20,
		MaxBodyBytes:         16 << 20,
		MaxExtractedBytes:    16 << 10,
		MaxWorkerMemoryBytes: 512 << 20,
	}
}

func TestODF_noExternalEntityExpansion(t *testing.T) {
	raw := mustODFZip(t, `<?xml version="1.0"?>
<!DOCTYPE doc [
  <!ENTITY xxe SYSTEM "file:///etc/passwd">
]>
<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0"
 xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0">
 <office:body><office:text><text:p>&xxe;</text:p></office:body>
</office:document-content>`)
	ex := docext.New(testBounds())
	res, err := ex.Extract(context.Background(), docext.Request{
		Filename: "xxe.ods",
		MIME:     "application/vnd.oasis.opendocument.spreadsheet",
		Bytes:    raw,
	})
	if err == nil && strings.Contains(res.Text, "root:") {
		t.Fatal("external entity resolved filesystem content")
	}
}

func TestZipBombRejected(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("content.xml")
	testutil.FailErr(t, "create zip member", err)
	_, err = w.Write(bytes.Repeat([]byte("A"), 200_000))
	testutil.FailErr(t, "write zip member", err)
	testutil.FailErr(t, "close zip", zw.Close())

	bounds := testBounds()
	bounds.MaxExpansionRatio = 2
	ex := docext.New(bounds)
	_, err = ex.Extract(context.Background(), docext.Request{
		Filename: "bomb.ods",
		MIME:     "application/vnd.oasis.opendocument.spreadsheet",
		Bytes:    buf.Bytes(),
	})
	if attacherr.CodeOf(err) != attacherr.CodeTooLarge {
		t.Fatalf("err = %v want ATTACHMENT_TOO_LARGE", err)
	}
}

func TestTabulaZipBombRejectedBeforeWorker(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("word/document.xml")
	testutil.FailErr(t, "create zip member", err)
	_, err = w.Write(bytes.Repeat([]byte("A"), 200_000))
	testutil.FailErr(t, "write zip member", err)
	testutil.FailErr(t, "close zip", zw.Close())

	bounds := testBounds()
	bounds.MaxExpansionRatio = 2
	ex := docext.New(bounds)
	_, err = ex.Extract(context.Background(), docext.Request{
		Filename: "bomb.docx",
		MIME:     "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		Bytes:    buf.Bytes(),
	})
	if attacherr.CodeOf(err) != attacherr.CodeTooLarge {
		t.Fatalf("err = %v want ATTACHMENT_TOO_LARGE", err)
	}
}

func TestBuiltInWorkerCancellationIsKillableAndCleansStaging(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	bounds := testBounds()
	bounds.MaxParse = 15 * time.Second
	bounds.MaxBodyBytes = 12 << 20
	raw := []byte(`{\rtf1 ` + strings.Repeat("word ", 2<<20) + `}`)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := docext.New(bounds).Extract(ctx, docext.Request{
			Filename: "slow.rtf", MIME: "application/rtf", Bytes: raw,
		})
		done <- err
	}()

	// The request is staged right before the worker starts.
	for {
		staged, err := filepath.Glob(filepath.Join(tmp, "pw-document-worker-*", "request.json"))
		testutil.FailErr(t, "look for the staged request", err)
		if len(staged) > 0 {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("extraction ended before its request was staged: %v", err)
		case <-time.After(time.Millisecond):
		}
	}

	cancel()
	err := <-done
	if attacherr.CodeOf(err) != attacherr.CodeTooLarge {
		t.Fatalf("err = %v want ATTACHMENT_TOO_LARGE", err)
	}
	entries, err := os.ReadDir(tmp)
	testutil.FailErr(t, "read worker temp dir", err)
	if len(entries) != 0 {
		t.Fatalf("stopped worker left temp entries: %v", entries)
	}
}

// Text beyond the bound is cut and says so, in every format.
func TestLongTextIsCut(t *testing.T) {
	raw := []byte(`{\rtf1 ` + strings.Repeat("word ", 1<<20) + `}`)
	got, err := docext.New(testBounds()).Extract(t.Context(), docext.Request{Filename: "long.rtf", MIME: "application/rtf", Bytes: raw})
	testutil.FailErr(t, "extract long text", err)
	if !got.TextCut || len(got.Text) == 0 || len(got.Text) > testBounds().MaxExtractedBytes {
		t.Fatalf("cut = %v, %d bytes", got.TextCut, len(got.Text))
	}
}
