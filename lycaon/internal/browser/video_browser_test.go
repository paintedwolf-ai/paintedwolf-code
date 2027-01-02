package browser

import (
	"bytes"
	"encoding/base64"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-rod/rod/lib/proto"
	"github.com/ysmood/gson"

	"github.com/lycaon/lycaon/internal/browserengine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The fixtures are one second each of red, green, and blue at 320x180.
func videoFixture(t *testing.T, name, mime string) VideoMedia {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "video", name))
	testutil.FailErr(t, "read video fixture", err)
	return VideoMedia{MIME: mime, Bytes: raw}
}

// dominant names the strongest channel at a frame's center.
func dominant(t *testing.T, frame []byte) string {
	t.Helper()
	img, err := jpeg.Decode(bytes.NewReader(frame))
	testutil.FailErr(t, "decode frame", err)
	b := img.Bounds()
	r, g, bl, _ := img.At(b.Min.X+b.Dx()/2, b.Min.Y+b.Dy()/2).RGBA()
	switch {
	case r > g && r > bl:
		return "red"
	case g > r && g > bl:
		return "green"
	default:
		return "blue"
	}
}

func TestDecodeVideoDrawsTheFrameAtEachRequestedTime(t *testing.T) {
	pool := drivePool(t)
	for _, fx := range []struct{ name, mime string }{
		{"rgb.mp4", "video/mp4"},
		{"rgb.mov", "video/quicktime"},
		// Live-muxed like a browser recording: the container carries no duration.
		{"rgb-live.webm", "video/webm"},
	} {
		t.Run(fx.name, func(t *testing.T) {
			info, frames, err := pool.DecodeVideo(t.Context(), videoFixture(t, fx.name, fx.mime),
				VideoFrameRequest{TimesMS: []float64{500, 1500, 2500}, FrameWidth: 160})
			testutil.FailErr(t, "decode", err)
			if info.Width != 320 || info.Height != 180 || info.DurationMS < 2900 || info.DurationMS > 3100 {
				t.Fatalf("info = %+v", info)
			}
			want := []string{"red", "green", "blue"}
			if len(frames) != len(want) {
				t.Fatalf("frames = %d", len(frames))
			}
			for i, f := range frames {
				if got := dominant(t, f.JPEG); got != want[i] {
					t.Fatalf("frame at %v ms is %s, want %s", f.AtMS, got, want[i])
				}
				img, err := jpeg.Decode(bytes.NewReader(f.JPEG))
				testutil.FailErr(t, "decode frame", err)
				if img.Bounds().Dx() != 160 || img.Bounds().Dy() != 90 {
					t.Fatalf("frame size = %v, want 160x90", img.Bounds())
				}
			}
		})
	}
}

// quadrantVideoFixture records a 320x180 WebM whose four corners have distinct colors:
// top-left red, top-right green, bottom-left blue, bottom-right yellow.
func quadrantVideoFixture(t *testing.T, pool *Pool) VideoMedia {
	t.Helper()
	page, err := pool.NewPage(t.Context(), 320, 180)
	testutil.FailErr(t, "open quadrant video page", err)
	defer func() { _ = closePage(t.Context(), page) }()
	res, err := page.Context(t.Context()).Eval(`async () => {
		const c = document.createElement("canvas");
		c.width = 320;
		c.height = 180;
		const g = c.getContext("2d");
		const draw = (tick) => {
			g.fillStyle = "#ff0000"; g.fillRect(0, 0, 160, 90);
			g.fillStyle = "#00ff00"; g.fillRect(160, 0, 160, 90);
			g.fillStyle = "#0000ff"; g.fillRect(0, 90, 160, 90);
			g.fillStyle = "#ffff00"; g.fillRect(160, 90, 160, 90);
			g.fillStyle = tick % 2 === 0 ? "#000000" : "#ffffff";
			g.fillRect(159, 89, 2, 2);
		};
		draw(0);
		const stream = c.captureStream(30);
		const rec = new MediaRecorder(stream, { mimeType: "video/webm" });
		const chunks = [];
		rec.ondataavailable = (e) => { if (e.data && e.data.size > 0) chunks.push(e.data); };
		const done = new Promise((resolve, reject) => {
			rec.onstop = () => resolve();
			rec.onerror = (e) => reject(e.error || new Error("recorder failed"));
		});
		rec.start();
		for (let i = 1; i <= 6; i++) {
			draw(i);
			await new Promise((r) => requestAnimationFrame(r));
		}
		rec.stop();
		await done;
		const blob = new Blob(chunks, { type: "video/webm" });
		const bytes = new Uint8Array(await blob.arrayBuffer());
		let bin = "";
		for (let i = 0; i < bytes.length; i++) bin += String.fromCharCode(bytes[i]);
		return btoa(bin);
	}`)
	testutil.FailErr(t, "record quadrant video", err)
	raw, err := base64.StdEncoding.DecodeString(res.Value.Str())
	testutil.FailErr(t, "decode quadrant video base64", err)
	if len(raw) == 0 {
		t.Fatal("recorded quadrant video is empty")
	}
	return VideoMedia{MIME: "video/webm", Bytes: raw}
}

func cornerColor(t *testing.T, frame []byte) string {
	t.Helper()
	img, err := jpeg.Decode(bytes.NewReader(frame))
	testutil.FailErr(t, "decode frame", err)
	b := img.Bounds()
	r, g, bl, _ := img.At(b.Min.X+b.Dx()/2, b.Min.Y+b.Dy()/2).RGBA()
	switch {
	case r > 0x8000 && g > 0x8000 && bl < 0x4000:
		return "yellow"
	case r > 0x8000 && g < 0x4000 && bl < 0x4000:
		return "red"
	case g > 0x8000 && r < 0x4000 && bl < 0x4000:
		return "green"
	case bl > 0x8000 && r < 0x4000 && g < 0x4000:
		return "blue"
	default:
		return "other"
	}
}

func TestDecodeVideoCropsToARegion(t *testing.T) {
	pool := drivePool(t)
	quad := quadrantVideoFixture(t, pool)
	for _, tc := range []struct {
		name string
		crop VideoCrop
		want string
	}{
		{name: "top-left", crop: VideoCrop{X: 20, Y: 15, Width: 100, Height: 50}, want: "red"},
		{name: "top-right", crop: VideoCrop{X: 180, Y: 15, Width: 100, Height: 50}, want: "green"},
		{name: "bottom-left", crop: VideoCrop{X: 20, Y: 110, Width: 100, Height: 50}, want: "blue"},
		{name: "bottom-right", crop: VideoCrop{X: 180, Y: 110, Width: 100, Height: 50}, want: "yellow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			crop := tc.crop
			_, frames, err := pool.DecodeVideo(t.Context(), quad,
				VideoFrameRequest{TimesMS: []float64{0}, Crop: &crop, FrameWidth: 960})
			testutil.FailErr(t, "decode crop", err)
			img, err := jpeg.Decode(bytes.NewReader(frames[0].JPEG))
			testutil.FailErr(t, "decode frame", err)
			// A crop is never enlarged past its own pixels.
			if img.Bounds().Dx() != 100 || img.Bounds().Dy() != 50 {
				t.Fatalf("crop size = %v, want 100x50", img.Bounds())
			}
			if got := cornerColor(t, frames[0].JPEG); got != tc.want {
				t.Fatalf("crop %+v color = %s, want %s", crop, got, tc.want)
			}
		})
	}
	_, _, err := pool.DecodeVideo(t.Context(), videoFixture(t, "rgb.mp4", "video/mp4"),
		VideoFrameRequest{TimesMS: []float64{0}, Crop: &VideoCrop{X: 400, Y: 0, Width: 10, Height: 10}})
	var rej *browserengine.RejectError
	if !errors.As(err, &rej) || rej.Code != policycode.VideoWindowInvalid || rej.Data["reason"] != "crop_outside_video" || rej.Data["width"] != 320 {
		t.Fatalf("crop outside the video = %v", err)
	}
}

func TestDecodeVideoSpreadsFramesAcrossAWindow(t *testing.T) {
	pool := drivePool(t)
	media := videoFixture(t, "rgb.mp4", "video/mp4")
	_, frames, err := pool.DecodeVideo(t.Context(), media, VideoFrameRequest{Spread: 4, StartMS: 1000, EndMS: 2000, FrameWidth: 64})
	testutil.FailErr(t, "decode window", err)
	if len(frames) != 4 || frames[0].AtMS != 1125 || frames[3].AtMS != 1875 {
		t.Fatalf("window frames at %v", frameTimes(frames))
	}
	for _, f := range frames {
		if dominant(t, f.JPEG) != "green" {
			t.Fatalf("frame at %v left the green second", f.AtMS)
		}
	}
	_, _, err = pool.DecodeVideo(t.Context(), media, VideoFrameRequest{Spread: 2, StartMS: 5000})
	var rej *browserengine.RejectError
	if !errors.As(err, &rej) || rej.Code != policycode.VideoWindowInvalid || rej.Data["reason"] != "window_outside_video" {
		t.Fatalf("window past the end = %v", err)
	}
}

func frameTimes(frames []VideoFrame) []float64 {
	out := make([]float64, len(frames))
	for i, f := range frames {
		out[i] = f.AtMS
	}
	return out
}

func TestOverviewVideoSpreadsLabeledFramesAcrossTheWholeVideo(t *testing.T) {
	pool := drivePool(t)
	sheet, err := pool.OverviewVideo(t.Context(), videoFixture(t, "rgb.mp4", "video/mp4"))
	testutil.FailErr(t, "overview", err)
	if len(sheet.Frames) != videoOverviewFrames || sheet.Frames[0] > 200 || sheet.Frames[len(sheet.Frames)-1] < 2800 {
		t.Fatalf("frames at %v", sheet.Frames)
	}
	img, err := png.Decode(bytes.NewReader(sheet.Sheet))
	testutil.FailErr(t, "decode sheet", err)
	if img.Bounds().Dx() > 2048 || img.Bounds().Dx() <= img.Bounds().Dy() {
		t.Fatalf("sheet = %v", img.Bounds())
	}
}

func TestDecodeVideoRejectsWhatTheBrowserCannotPlay(t *testing.T) {
	pool := drivePool(t)
	for _, media := range []VideoMedia{
		// Chrome for Testing ships no HEVC decoder.
		videoFixture(t, "rgb-hevc.mp4", "video/mp4"),
		{MIME: "video/mp4", Bytes: []byte("\x00\x00\x00\x18ftypmp42 not a real movie")},
	} {
		_, _, err := pool.DecodeVideo(t.Context(), media, VideoFrameRequest{Spread: 2})
		var rej *browserengine.RejectError
		if !errors.As(err, &rej) || rej.Code != policycode.VideoUndecodable {
			t.Fatalf("undecodable video = %v", err)
		}
	}
	_, _, err := pool.DecodeVideo(t.Context(), videoFixture(t, "rgb.mp4", "video/mp4"), VideoFrameRequest{Spread: MaxVideoFrames + 1})
	var rej *browserengine.RejectError
	if !errors.As(err, &rej) || rej.Code != policycode.VideoFramesBounds {
		t.Fatalf("too many frames = %v", err)
	}
}

func TestVideoRangeAnswersInChunks(t *testing.T) {
	const size = 10 << 20
	cases := []struct {
		header     string
		start, end int
	}{
		{"", 0, videoRangeChunk - 1},
		{"bytes=0-", 0, videoRangeChunk - 1},
		{"bytes=100-199", 100, 199},
		{"bytes=-1000", size - 1000, size - 1},
		{"bytes=9437184-", 9437184, size - 1},
	}
	for _, c := range cases {
		headers := proto.NetworkHeaders{}
		if c.header != "" {
			headers["Range"] = gson.New(c.header)
		}
		start, end := videoRange(headers, size)
		if start != c.start || end != c.end {
			t.Fatalf("%q = %d-%d, want %d-%d", c.header, start, end, c.start, c.end)
		}
	}
}

func TestSheetColumnsWidenForPortraitVideo(t *testing.T) {
	if got := sheetColumnsFor(12, image.NewGray(image.Rect(0, 0, 90, 160))); got != 6 {
		t.Fatalf("portrait columns = %d", got)
	}
	if got := sheetColumnsFor(12, image.NewGray(image.Rect(0, 0, 160, 90))); got != sheetColumns {
		t.Fatalf("landscape columns = %d", got)
	}
}
