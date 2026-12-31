package jq

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestJSONStreamsPreserveLeadingZeroExponents(t *testing.T) {
	cases := []struct {
		literal string
		want    string
	}{
		{"1e-09", "1E-9"},
		{"1e-08", "1E-8"},
		{"1e+09", "1E+9"},
		{"1E08", "1E+8"},
		{"1e010", "1E+10"},
		{"-2.5e-09", "-2.5E-9"},
		{"1e00", "1"},
		{"1e-05", "0.00001"},
	}
	limits := DecodeLimits{MaximumDepth: 128, MaximumScalarBytes: 1024}
	for _, tc := range cases {
		t.Run(tc.literal, func(t *testing.T) {
			plain := NewValueStream(strings.NewReader(tc.literal))
			gotPlain, err := plain.Decode()
			if err != nil {
				t.Fatalf("plain decode %q failed: %v", tc.literal, err)
			}
			rawPlain, err := EncodeJSON(gotPlain, false)
			if err != nil {
				t.Fatalf("encode plain %q failed: %v", tc.literal, err)
			}
			if string(rawPlain) != tc.want {
				t.Fatalf("plain value stream(%q) = %s, want %s", tc.literal, rawPlain, tc.want)
			}

			bounded := NewBoundedValueStream(t.Context(), strings.NewReader(tc.literal), limits, nil, 1<<20)
			defer bounded.Close()
			gotBounded, err := bounded.Decode()
			if err != nil {
				t.Fatalf("bounded decode %q failed: %v", tc.literal, err)
			}
			rawBounded, err := EncodeJSON(gotBounded, false)
			if err != nil {
				t.Fatalf("encode bounded %q failed: %v", tc.literal, err)
			}
			if string(rawBounded) != tc.want {
				t.Fatalf("bounded value stream(%q) = %s, want %s", tc.literal, rawBounded, tc.want)
			}

			events := NewEventStream(t.Context(), strings.NewReader("["+tc.literal+"]"), limits, nil)
			defer events.Close()
			var gotEvents []string
			for {
				ev, err := events.Decode()
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("event decode %q failed: %v", tc.literal, err)
				}
				rawEv, err := EncodeJSON(ev, false)
				if err != nil {
					t.Fatalf("encode event %q failed: %v", tc.literal, err)
				}
				gotEvents = append(gotEvents, string(rawEv))
			}
			wantEvents := "[[0]," + tc.want + "]\n[[0]]"
			if strings.Join(gotEvents, "\n") != wantEvents {
				t.Fatalf("event stream(%q) = %q, want %q", tc.literal, strings.Join(gotEvents, "\n"), wantEvents)
			}
		})
	}
}
