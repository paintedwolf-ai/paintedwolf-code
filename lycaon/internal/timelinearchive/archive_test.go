package timelinearchive_test

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelinearchive"
	"github.com/lycaon/lycaon/internal/timelinearchive/timelinearchivetest"
)

func TestPackUnpackAndPosterRoundTrip(t *testing.T) {
	scrollTop := 24.5
	m := timelinearchive.Manifest{
		DurationMS: 1200,
		Viewport:   timelinearchive.Size{Width: 800, Height: 600},
		Frames: []timelinearchive.Frame{
			{AtMS: 0, File: timelinearchive.FrameFile(0), Width: 800, Height: 600},
			{AtMS: 400, File: timelinearchive.FrameFile(1), Width: 800, Height: 600},
		},
		Actions: []timelinearchive.Action{
			{Index: 0, Type: "click", Label: "click #go", StartMS: 10, EndMS: 90, OK: true},
		},
		Events: []timelinearchive.Event{
			{AtMS: 120, Kind: "layout_shift", Detail: map[string]any{"value": 0.1}},
		},
		Watch: []timelinearchive.WatchTrack{
			{
				Selector: "#go",
				Samples: []timelinearchive.WatchSample{
					{AtMS: 50, Present: true, Box: &timelinearchive.Box{X: 10, Y: 20, Width: 100, Height: 40}, ScrollTop: &scrollTop},
				},
			},
		},
		Summary: timelinearchive.Summary{
			DurationMS: 1200,
			FrameCount: 2,
			Sheet:      []timelinearchive.SheetCell{{AtMS: 0, Frame: 0, Why: "start"}},
		},
	}
	frames := [][]byte{[]byte("jpeg-0"), []byte("jpeg-1")}
	poster := []byte("\x89PNG poster")
	archive, err := timelinearchive.Pack(m, frames, poster)
	testutil.FailErr(t, "Pack failed", err)
	got, entries, err := timelinearchivetest.Unpack(archive)
	testutil.FailErr(t, "Unpack failed", err)

	want := m
	want.Version = timelinearchive.FormatVersion
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unpacked manifest mismatch:\n got=%+v\nwant=%+v", got, want)
	}
	// The archive also holds the manifest and the poster.
	if len(entries) != len(frames)+2 {
		t.Fatalf("unpacked entry count = %d, want %d frames, the manifest and the poster", len(entries), len(frames))
	}
	for i, frame := range got.Frames {
		body, ok := entries[frame.File]
		if !ok {
			t.Fatalf("frame %d (%s) missing from unpacked entries", i, frame.File)
		}
		if !bytes.Equal(body, frames[i]) {
			t.Fatalf("frame %d (%s) = %q, want %q", i, frame.File, body, frames[i])
		}
	}
	gotPoster, err := timelinearchive.Poster(archive)
	if err != nil || !bytes.Equal(gotPoster, poster) {
		t.Fatalf("poster = %q, %v", gotPoster, err)
	}
}

func TestPackRefusesFramesThatDoNotMatchTheManifest(t *testing.T) {
	if _, err := timelinearchive.Pack(timelinearchive.Manifest{Frames: []timelinearchive.Frame{{File: timelinearchive.FrameFile(0)}}}, nil, nil); err == nil {
		t.Fatal("a manifest naming a missing frame was packed")
	}
	if _, err := timelinearchive.Poster([]byte("not a zip")); err == nil {
		t.Fatal("a non-archive yielded a poster")
	}
}
