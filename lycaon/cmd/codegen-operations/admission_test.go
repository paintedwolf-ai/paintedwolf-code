package main

import (
	"slices"
	"testing"
)

func TestAdmissionDeclarationsAcceptOnlyDeclaredValues(t *testing.T) {
	methods := []string{"GET", "HEAD", "OPTIONS", "POST", "PUT", "PATCH", "DELETE"}
	rateValues := append(slices.Clone(rateLimitClasses), "", "unknown_class")
	for _, method := range methods {
		for _, rateLimit := range rateValues {
			for _, controlRead := range []string{"", "bounded", "unbounded"} {
				gotRate, bounded, err := admissionDeclarations(method, rateLimit, controlRead)
				wantOK := (rateLimit == "" || slices.Contains(rateLimitClasses, rateLimit)) &&
					(controlRead == "" || (controlRead == "bounded" && method == "GET"))
				if (err == nil) != wantOK {
					t.Fatalf("%s rate=%q read=%q: err=%v want ok=%v", method, rateLimit, controlRead, err, wantOK)
				}
				if err == nil && (gotRate != rateLimit || bounded != (controlRead == "bounded")) {
					t.Fatalf("%s rate=%q read=%q: got %q %v", method, rateLimit, controlRead, gotRate, bounded)
				}
			}
		}
	}
}
