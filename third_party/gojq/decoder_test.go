package gojq

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestCanonicalNumberLeadingZeroExponents(t *testing.T) {
	cases := []struct {
		input string
		want  json.Number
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
	for _, tc := range cases {
		t.Run(tc.input, func(t *testing.T) {
			got, err := CanonicalNumber(json.Number(tc.input))
			if err != nil {
				t.Fatalf("CanonicalNumber(%q) returned unexpected error: %v", tc.input, err)
			}
			if got != tc.want {
				t.Fatalf("CanonicalNumber(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestCanonicalNumberRejectsMalformedAndOverflowExponents(t *testing.T) {
	invalid := []string{
		"1e",
		"1e+",
		"1e-",
		"1e08extra",
		"1e-09 1",
		"1e99999999999999999999",
		"-1e99999999999999999999",
		"1e-99999999999999999999",
		"1.5e-9223372036854775808",
		"10e9223372036854775807",
		"1e-9223372036854775808",
	}
	for _, input := range invalid {
		t.Run(input, func(t *testing.T) {
			got, err := CanonicalNumber(json.Number(input))
			if !errors.Is(err, errNumberLiteral) {
				t.Fatalf("CanonicalNumber(%q) = (%q, %v), want errNumberLiteral", input, got, err)
			}
		})
	}
}

func TestDecoderRejectsOverflowExponent(t *testing.T) {
	dec := NewDecoder(strings.NewReader("1e99999999999999999999"))
	got, err := dec.Decode()
	if !errors.Is(err, errNumberLiteral) {
		t.Fatalf("Decode(1e99999999999999999999) = (%v, %v), want errNumberLiteral", got, err)
	}
}
