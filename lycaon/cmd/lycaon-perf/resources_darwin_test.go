package main

import "testing"

func TestIsDecimalFD(t *testing.T) {
	for _, value := range []string{"0", "42", "999"} {
		if !isDecimal(value) {
			t.Errorf("isDecimal(%q) = false", value)
		}
	}
	for _, value := range []string{"", "txt", "12u"} {
		if isDecimal(value) {
			t.Errorf("isDecimal(%q) = true", value)
		}
	}
}

func TestFDMeasurementRequiresNumericDescriptors(t *testing.T) {
	for _, output := range []string{"", "p123\nn/tmp/file\n", "p123\nfcwd\nn/tmp\n", "unavailable"} {
		if count, err := parseFDCount(output); err == nil || count != 0 {
			t.Fatalf("parseFDCount(%q) = %d, %v; want missing measurement", output, count, err)
		}
	}
	if count, err := parseFDCount("p123\nfcwd\nf0\nn/dev/null\nf42\nn/tmp/file\n"); err != nil || count != 2 {
		t.Fatalf("numeric descriptor count = %d, %v", count, err)
	}
}
