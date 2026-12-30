// Package stock supplies the same recorded oracle to shell and host tests.
package stock

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

//go:embed stock.json
var data []byte

type Trial struct {
	Flags             []string
	SQL, Out          string
	Stdin, Diagnostic bool
	Status            int
}

func Compare(t *testing.T, run func(*testing.T, Trial)) {
	t.Helper()

	var corpus struct {
		Version string
		Cases   []Trial
	}
	if err := json.Unmarshal(data, &corpus); err != nil {
		t.Fatalf("decode corpus: %v", err)
	}
	const expectedCases = 129
	if corpus.Version == "" || len(corpus.Cases) != expectedCases {
		t.Fatalf("stock corpus version=%q cases=%d, want %d cases", corpus.Version, len(corpus.Cases), expectedCases)
	}
	for i, entry := range corpus.Cases {
		t.Run(fmt.Sprintf("%d-%s", i, strings.Join(entry.Flags, "_")), func(t *testing.T) {
			run(t, entry)
		})
	}
}
