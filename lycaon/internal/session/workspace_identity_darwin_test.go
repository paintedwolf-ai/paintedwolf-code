//go:build darwin

package session

import (
	"math"
	"testing"
)

func TestDarwinDeviceIDPreservesBitPattern(t *testing.T) {
	cases := []struct {
		in   int32
		want uint64
	}{
		{0, 0},
		{1, 1},
		{0x01000004, 0x01000004},
		{math.MaxInt32, 0x000000007fffffff},
		{-1, 0xffffffffffffffff},
		{math.MinInt32, 0xffffffff80000000},
	}
	for _, tc := range cases {
		if got := darwinDeviceID(tc.in); got != tc.want {
			t.Fatalf("darwinDeviceID(%d) = %#x, want %#x", tc.in, got, tc.want)
		}
	}
}
