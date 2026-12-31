package contactsheet

import (
	"archive/zip"
	"bytes"
	"image"
	"image/color"
	"image/png"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func frame(w, h int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 120, A: 255})
		}
	}
	return img
}

func TestComposeFitsTheGridInsideTheEdgeBudget(t *testing.T) {
	cells := make([]Cell, 12)
	for i := range cells {
		cells[i] = Cell{Image: frame(1280, 800), Label: "1.25s · after click the long button label that must be elided"}
	}
	raw, err := Compose(cells, Options{MaxEdge: 2048, Columns: 4})
	testutil.FailErr(t, "Compose failed", err)
	img, err := png.Decode(bytes.NewReader(raw))
	testutil.FailErr(t, "png.Decode failed", err)
	b := img.Bounds()
	if b.Dx() > 2048 || b.Dy() > 2048 || b.Dx() < 1500 {
		t.Fatalf("sheet is %dx%d", b.Dx(), b.Dy())
	}

	// 33 frames of 1004x393 in 4 columns previously rounded up to 2051px height.
	for _, tc := range []struct {
		name      string
		count     int
		w, h      int
		cols, max int
	}{
		{"33_wide_4cols", 33, 1004, 393, 4, 2048},
		{"17_tall_3cols", 17, 400, 900, 3, 1024},
		{"25_square_5cols", 25, 600, 600, 5, 1600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := solidFrame(tc.w, tc.h, color.RGBA{R: 80, G: 120, B: 160, A: 255})
			grid := make([]Cell, tc.count)
			for i := range grid {
				grid[i] = Cell{Image: f, Label: "frame"}
			}
			encoded, err := Compose(grid, Options{MaxEdge: tc.max, Columns: tc.cols})
			testutil.FailErr(t, "Compose "+tc.name, err)
			decoded, err := png.Decode(bytes.NewReader(encoded))
			testutil.FailErr(t, "png.Decode "+tc.name, err)
			db := decoded.Bounds()
			if db.Dx() > tc.max || db.Dy() > tc.max {
				t.Fatalf("%s sheet = %dx%d, exceeds MaxEdge %d", tc.name, db.Dx(), db.Dy(), tc.max)
			}
		})
	}
}

func TestComposeNeverEnlargesSmallFrames(t *testing.T) {
	raw, err := Compose([]Cell{{Image: frame(200, 100), Label: "0.00s · start"}}, Options{MaxEdge: 2048, Columns: 4})
	testutil.FailErr(t, "Compose failed", err)
	img, _ := png.Decode(bytes.NewReader(raw))
	if img.Bounds().Dx() != 200+2*gutter {
		t.Fatalf("single small frame sheet width = %d", img.Bounds().Dx())
	}
	if _, err := Compose(nil, Options{MaxEdge: 2048, Columns: 4}); err == nil {
		t.Fatal("an empty sheet was composed")
	}
}

func TestClockLabelReadsMinutesSecondsAndTenths(t *testing.T) {
	for ms, want := range map[float64]string{0: "0:00.0", 61_250: "1:01.3", 599_990: "10:00.0"} {
		if got := ClockLabel(ms); got != want {
			t.Fatalf("ClockLabel(%v) = %q, want %q", ms, got, want)
		}
	}
}

func solidFrame(w, h int, c color.RGBA) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func TestFilmstripPosterComposesFramesFromZip(t *testing.T) {
	var redBuf, blueBuf bytes.Buffer
	testutil.FailErr(t, "png.Encode red", png.Encode(&redBuf, solidFrame(64, 64, color.RGBA{R: 220, G: 20, B: 20, A: 255})))
	testutil.FailErr(t, "png.Encode blue", png.Encode(&blueBuf, solidFrame(64, 64, color.RGBA{R: 20, G: 20, B: 220, A: 255})))
	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	for _, entry := range []struct {
		name string
		data []byte
	}{
		{"000.png", redBuf.Bytes()},
		{"001.png", blueBuf.Bytes()},
		{"manifest.json", []byte(`{"version":1,"frames":[{"index":0,"file":"000.png","caption":"initial"},{"index":1,"file":"001.png","caption":"click #next"}]}`)},
	} {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: entry.name, Method: zip.Store})
		testutil.FailErr(t, "CreateHeader", err)
		_, err = w.Write(entry.data)
		testutil.FailErr(t, "Write", err)
	}
	testutil.FailErr(t, "Close", zw.Close())

	assertCellsInOrder := func(label string, raw []byte) {
		t.Helper()
		img, err := png.Decode(bytes.NewReader(raw))
		testutil.FailErr(t, label+": png.Decode", err)
		b := img.Bounds()
		if b.Dx() <= 0 || b.Dy() <= 0 {
			t.Fatalf("%s: unexpected sheet dimensions: %v", label, b)
		}
		// Sample interiors below the label strip for cell 0 (left) and cell 1 (right).
		sampleY := b.Min.Y + b.Dy()*2/3
		leftX := b.Min.X + b.Dx()/4
		rightX := b.Min.X + b.Dx()*3/4
		lr, _, lb, _ := img.At(leftX, sampleY).RGBA()
		rr, _, rb, _ := img.At(rightX, sampleY).RGBA()
		if lr>>8 < 180 || lb>>8 > 60 {
			t.Fatalf("%s: cell 0 interior pixel at (%d,%d) = (R=%d,B=%d), want red frame 0", label, leftX, sampleY, lr>>8, lb>>8)
		}
		if rb>>8 < 180 || rr>>8 > 60 {
			t.Fatalf("%s: cell 1 interior pixel at (%d,%d) = (R=%d,B=%d), want blue frame 1", label, rightX, sampleY, rr>>8, rb>>8)
		}
	}

	sheet, err := FilmstripPoster(zbuf.Bytes(), 0)
	testutil.FailErr(t, "FilmstripPoster", err)
	assertCellsInOrder("manifest fallback", sheet)
	if got := FilmstripFrameLabel(0, ""); got != "#1" {
		t.Fatalf("FilmstripFrameLabel(0, empty) = %q, want #1", got)
	}
	if got := FilmstripFrameLabel(1, "click #next"); got != "#2 · click #next" {
		t.Fatalf("FilmstripFrameLabel(1, caption) = %q", got)
	}

	// Pre-composed poster.png fast path.
	var pbuf bytes.Buffer
	pzw := zip.NewWriter(&pbuf)
	pw, err := pzw.CreateHeader(&zip.FileHeader{Name: "poster.png", Method: zip.Store})
	testutil.FailErr(t, "CreateHeader poster", err)
	_, err = pw.Write(sheet)
	testutil.FailErr(t, "Write poster", err)
	testutil.FailErr(t, "Close poster zip", pzw.Close())
	fastSheet, err := FilmstripPoster(pbuf.Bytes(), 2048)
	testutil.FailErr(t, "FilmstripPoster fast path", err)
	if !bytes.Equal(fastSheet, sheet) {
		t.Fatal("expected pre-composed poster.png bytes")
	}
	assertCellsInOrder("packed poster.png", fastSheet)

	// Error cases.
	if _, err := FilmstripPoster([]byte("not-a-zip"), 2048); err == nil {
		t.Fatal("expected error for invalid zip")
	}
	for _, entries := range [][]struct {
		name string
		data []byte
	}{
		{},
		{{"manifest.json", []byte(`{`)}},
		{{"manifest.json", []byte(`{"version":1,"frames":[]}`)}},
		{{"manifest.json", []byte(`{"version":1,"frames":[{"index":0,"file":"000.png"}]}`)}},
		{{"000.png", []byte("corrupt")}, {"manifest.json", []byte(`{"version":1,"frames":[{"index":0,"file":"000.png"}]}`)}},
	} {
		var ebuf bytes.Buffer
		ezw := zip.NewWriter(&ebuf)
		for _, e := range entries {
			ew, _ := ezw.CreateHeader(&zip.FileHeader{Name: e.name, Method: zip.Store})
			_, _ = ew.Write(e.data)
		}
		_ = ezw.Close()
		if _, err := FilmstripPoster(ebuf.Bytes(), 2048); err == nil {
			t.Fatalf("expected error for malformed filmstrip entries %+v", entries)
		}
	}
}
