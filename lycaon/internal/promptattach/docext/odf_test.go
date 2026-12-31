package docext

import (
	"archive/zip"
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/promptattach/attacherr"
	"github.com/lycaon/lycaon/internal/promptattach/docformat"
)

func buildTestODP(t *testing.T, slideCount int) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("content.xml")
	if err != nil {
		t.Fatalf("create content.xml: %v", err)
	}
	var xmlBuf strings.Builder
	xmlBuf.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	xmlBuf.WriteString(`<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" xmlns:draw="urn:oasis:names:tc:opendocument:xmlns:drawing:1.0" xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0">`)
	xmlBuf.WriteString(`<office:body><office:presentation>`)
	for i := 1; i <= slideCount; i++ {
		fmt.Fprintf(&xmlBuf, `<draw:page draw:name="page%d"><draw:frame><draw:text-box><text:p>Slide %d</text:p></draw:text-box></draw:frame></draw:page>`, i, i)
	}
	xmlBuf.WriteString(`</office:presentation></office:body></office:document-content>`)
	if _, err := w.Write([]byte(xmlBuf.String())); err != nil {
		t.Fatalf("write content.xml: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close odp zip: %v", err)
	}
	return buf.Bytes()
}

func TestExtractODPCountsDrawPagesAndEnforcesSlideCap(t *testing.T) {
	t.Parallel()

	bounds := Bounds{
		MaxBodyBytes:      1 << 20,
		MaxExpansionRatio: 100,
		MaxPages:          100,
		MaxSlides:         3,
		MaxExtractedBytes: 1 << 20,
	}

	atLimit, err := extractODFDirect(docformat.ODP, boundedRequest{
		Bytes:  buildTestODP(t, 3),
		Bounds: bounds,
	})
	if err != nil {
		t.Fatalf("at slide limit: unexpected error: %v", err)
	}
	if atLimit.UnitCount != 3 {
		t.Fatalf("at slide limit: UnitCount = %d, want 3", atLimit.UnitCount)
	}
	if !strings.Contains(atLimit.Text, "Slide 1") || !strings.Contains(atLimit.Text, "Slide 3") {
		t.Fatalf("at slide limit: unexpected text %q", atLimit.Text)
	}

	_, err = extractODFDirect(docformat.ODP, boundedRequest{
		Bytes:  buildTestODP(t, 4),
		Bounds: bounds,
	})
	if attacherr.CodeOf(err) != attacherr.CodeTooLarge {
		t.Fatalf("above slide limit: err = %v, want TooLarge", err)
	}
}
