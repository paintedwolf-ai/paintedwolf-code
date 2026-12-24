// Package storedtext declares which stored columns hold text from a tool, a
// message or a worker, and screens them again when a secret becomes known.
package storedtext

import (
	"bytes"
	_ "embed"
	"fmt"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/db"
	"gopkg.in/yaml.v3"
)

//go:embed stores.yaml
var storesYAML []byte

// Declaration covers every text column of the store.
type Declaration struct {
	Tables map[string]Table `yaml:"tables"`
}

// Table declares the text columns of one table.
type Table struct {
	Screened []Rows `yaml:"screened"`
	// Owner is the bound store that rewrites the Owned columns.
	Owner string   `yaml:"owner"`
	Owned []string `yaml:"owned"`
	// Unscreened are the other columns, under the reason stores.yaml explains.
	Unscreened Unscreened `yaml:",inline"`
}

// Unscreened lists columns a sweep leaves as they are.
type Unscreened struct {
	Record  []string `yaml:"record"`
	Place   []string `yaml:"place"`
	Files   []string `yaml:"files"`
	Project []string `yaml:"project"`
	Exact   []string `yaml:"exact"`
	Sealed  []string `yaml:"sealed"`
	Audit   []string `yaml:"audit"`
	Transit []string `yaml:"transit"`
}

// Rows are the columns to screen in the rows a session holds.
type Rows struct {
	// Where selects them; ?1 is the session.
	Where string `yaml:"rows"`
	// Session and Settled take its place for rows the host acts on until one
	// of the Settled times is set. Open is a state that goes on all the same.
	Session string            `yaml:"session"`
	Settled []string          `yaml:"settled"`
	Open    map[string]string `yaml:"open"`
	Text    []string          `yaml:"text"`
	JSON    []string          `yaml:"json"`
	// SHA256 maps a digest column to the column it covers.
	SHA256 map[string]string `yaml:"sha256"`
}

// where selects the rows a sweep may change now.
func (r Rows) where() string {
	if len(r.Settled) == 0 {
		return r.Where
	}
	return `"` + r.Session + `" = ?1 AND ` + r.settling("").Ended("")
}

func (r Rows) settling(table string) db.SettledText {
	return db.SettledText{Table: table, Session: r.Session, Settled: r.Settled, Open: r.Open, Text: r.Text, JSON: r.JSON}
}

// open selects the rows that the write which ends them will screen.
func (r Rows) open() string {
	return `"` + r.Session + `" = ?1 AND NOT (` + r.settling("").Ended("") + `)`
}

// Columns lists every column the table declares, repeats included.
func (t Table) Columns() []string {
	left := t.Unscreened
	columns := slices.Concat(t.Owned, left.Record, left.Place, left.Files, left.Project, left.Exact, left.Sealed, left.Audit, left.Transit)
	for _, rows := range t.Screened {
		columns = append(columns, rows.Text...)
		columns = append(columns, rows.JSON...)
		for digest := range rows.SHA256 {
			columns = append(columns, digest)
		}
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
