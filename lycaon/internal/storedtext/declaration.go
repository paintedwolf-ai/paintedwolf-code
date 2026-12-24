// Package storedtext declares which stored columns hold text from a tool, a
// message or a worker, and screens them again when a secret becomes known.
package storedtext

import (
	"bytes"
	_ "embed"
	"fmt"
	"slices"
	"sync"

	"gopkg.in/yaml.v3"
)

//go:embed stores.yaml
var storesYAML []byte

// Declaration covers every text column of the store.
type Declaration struct {
	// Reasons says why a column under that name is not screened again.
	Reasons map[string]string `yaml:"reasons"`
	Tables  map[string]Table  `yaml:"tables"`
}

// Table declares the text columns of one table.
type Table struct {
	Screened []Rows `yaml:"screened"`
	// Owner is the bound store that rewrites the Owned columns.
	Owner   string              `yaml:"owner"`
	Owned   []string            `yaml:"owned"`
	Reasons map[string][]string `yaml:",inline"`
}

// Rows are the columns to screen in the rows a session holds.
type Rows struct {
	// Where selects them; ?1 is the session.
	Where string   `yaml:"rows"`
	Text  []string `yaml:"text"`
	JSON  []string `yaml:"json"`
	// SHA256 maps a digest column to the column it covers.
	SHA256 map[string]string `yaml:"sha256"`
}

// Columns lists every column the table declares, repeats included.
func (t Table) Columns() []string {
	columns := slices.Clone(t.Owned)
	for _, rows := range t.Screened {
		columns = append(columns, rows.Text...)
		columns = append(columns, rows.JSON...)
		for digest := range rows.SHA256 {
			columns = append(columns, digest)
		}
	}
	for _, reason := range t.Reasons {
		columns = append(columns, reason...)
	}
	return columns
}

// Declared returns the declaration the sweep follows.
var Declared = sync.OnceValue(func() Declaration {
	var out Declaration
	decoder := yaml.NewDecoder(bytes.NewReader(storesYAML))
	decoder.KnownFields(true)
	if err := decoder.Decode(&out); err != nil {
		panic(fmt.Sprintf("stored text declaration: %v", err))
	}
	return out
})

// Owners lists the stores that must be bound.
func (d Declaration) Owners() []string {
	var owners []string
	for _, table := range d.Tables {
		if table.Owner != "" && !slices.Contains(owners, table.Owner) {
			owners = append(owners, table.Owner)
		}
	}
	slices.Sort(owners)
	return owners
}
