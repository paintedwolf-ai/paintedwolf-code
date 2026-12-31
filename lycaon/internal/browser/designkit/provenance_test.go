package designkit

import (
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Catalog and raw provenance rows stay one-to-one without duplicates or case collisions.
func TestProvenanceCoversCatalogExactly(t *testing.T) {
	rawData, err := readEmbedded("provenance.yaml")
	testutil.FailErr(t, "readEmbedded provenance.yaml failed", err)

	byFamily, rawRows, err := parseProvenance(rawData, readEmbedded)
	testutil.FailErr(t, "parseProvenance failed", err)

	catalogFonts := GetCatalog().Fonts
	if len(rawRows) != len(catalogFonts) {
		t.Fatalf("raw provenance has %d rows, catalog has %d families", len(rawRows), len(catalogFonts))
	}

	rawSeen := make(map[string]int, len(rawRows))
	for i, row := range rawRows {
		norm := strings.ToLower(strings.TrimSpace(row.Family))
		if prev, dup := rawSeen[norm]; dup {
			t.Fatalf("duplicate raw provenance family %q at row %d (first at row %d)", row.Family, i, prev)
		}
		rawSeen[norm] = i
		f, ok := LookupFont(row.Family)
		if !ok {
			t.Fatalf("raw provenance row %d family %q not in catalog", i, row.Family)
		}
		if row.Family != f.Family {
			t.Fatalf("raw provenance row %d family %q differs in casing from catalog %q", i, row.Family, f.Family)
		}
	}

	for _, family := range catalogFonts {
		f, ok := LookupFont(family)
		if !ok {
			t.Fatalf("catalog font %q cannot be resolved", family)
		}
		entry, ok := byFamily[family]
		if !ok {
			t.Fatalf("font %q has no provenance entry", f.Family)
		}
		if entry.File != "fonts/"+f.File {
			t.Fatalf("font %q: provenance file %q, catalog file %q", f.Family, entry.File, f.File)
		}
		if entry.License == "" || entry.LicenseFile == "" || entry.Copyright == "" {
			t.Fatalf("font %q: incomplete provenance %#v", f.Family, entry)
		}
		licenseBytes, err := readEmbedded(entry.LicenseFile)
		if err != nil {
			t.Fatalf("font %q: licence %q not embedded: %v", f.Family, entry.LicenseFile, err)
		}
		firstLine, _, _ := strings.Cut(string(licenseBytes), "\n")
		firstLine = strings.TrimSpace(strings.TrimSuffix(firstLine, "\r"))
		normFirst := strings.Replace(firstLine, "Copyright © ", "Copyright ", 1)
		normWant := strings.Replace(strings.TrimSpace(entry.Copyright), "Copyright © ", "Copyright ", 1)
		if !strings.HasPrefix(normFirst, normWant) {
			t.Fatalf("font %q: provenance copyright %q disagrees with first line of %s: %q", f.Family, entry.Copyright, entry.LicenseFile, firstLine)
		}
	}

	if len(byFamily) != len(catalogFonts) {
		t.Fatalf("provenance lists %d fonts, catalog has %d", len(byFamily), len(catalogFonts))
	}
}

func TestParseProvenanceRejectsDuplicateAndCaseCollidingFamilies(t *testing.T) {
	readStub := func(path string) ([]byte, error) {
		return []byte("license text for " + path), nil
	}
	baseHeader := `kit_version: 1
origin: http://lycaon.designkit/
icons:
  license: ISC
  license_file: licenses/Lucide-ISC.txt
fonts:
`
	t.Run("duplicate family with contradictory license rejected in both orders", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			rows string
		}{
			{
				name: "bad license first then valid license",
				rows: `  - family: Literata
    file: fonts/Literata.woff2
    license: OFL-1.1
    license_file: licenses/OFL-spacegrotesk.txt
    copyright: Copyright A
  - family: Literata
    file: fonts/Literata.woff2
    license: OFL-1.1
    license_file: licenses/OFL-literata.txt
    copyright: Copyright B
`,
			},
			{
				name: "valid license first then bad license",
				rows: `  - family: Literata
    file: fonts/Literata.woff2
    license: OFL-1.1
    license_file: licenses/OFL-literata.txt
    copyright: Copyright B
  - family: Literata
    file: fonts/Literata.woff2
    license: OFL-1.1
    license_file: licenses/OFL-spacegrotesk.txt
    copyright: Copyright A
`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, _, err := parseProvenance([]byte(baseHeader+tc.rows), readStub)
				if err == nil {
					t.Fatal("expected duplicate family error, got nil")
				}
				if !strings.Contains(err.Error(), "duplicate provenance family") {
					t.Fatalf("unexpected error: %v", err)
				}
			})
		}
	})

	t.Run("case-colliding family rejected per LookupFont semantics", func(t *testing.T) {
		rows := `  - family: DM Sans
    file: fonts/DMSans.woff2
    license: OFL-1.1
    license_file: licenses/OFL-dmsans.txt
    copyright: Copyright A
  - family: dm sans
    file: fonts/DMSans.woff2
    license: OFL-1.1
    license_file: licenses/OFL-dmsans.txt
    copyright: Copyright A
`
		_, _, err := parseProvenance([]byte(baseHeader+rows), readStub)
		if err == nil {
			t.Fatal("expected case-collision duplicate family error, got nil")
		}
		if !strings.Contains(err.Error(), "duplicate provenance family") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("distinct families sharing one valid license file remain valid", func(t *testing.T) {
		rows := `  - family: DM Sans
    file: fonts/DMSans.woff2
    license: OFL-1.1
    license_file: licenses/OFL-shared.txt
    copyright: Copyright A
  - family: IBM Plex Sans
    file: fonts/IBMPlexSans.woff2
    license: OFL-1.1
    license_file: licenses/OFL-shared.txt
    copyright: Copyright B
`
		byFamily, rawRows, err := parseProvenance([]byte(baseHeader+rows), readStub)
		testutil.FailErr(t, "distinct families with shared license file should succeed", err)
		if len(rawRows) != 2 || len(byFamily) != 2 {
			t.Fatalf("got %d raw rows / %d map entries, want 2", len(rawRows), len(byFamily))
		}
	})
}

func TestFontProvenanceForUnknownFamily(t *testing.T) {
	if _, err := FontProvenanceFor("Comic Sans MS"); err == nil {
		t.Fatal("expected an error for a family outside the catalog")
	}
}

func TestFontProvenancePermitsRedistribution(t *testing.T) {
	for _, family := range GetCatalog().Fonts {
		entry, err := FontProvenanceFor(family)
		testutil.FailErr(t, "FontProvenanceFor failed", err)
		// Bundled fonts require redistribution-friendly licensing.
		if !strings.HasPrefix(entry.License, "OFL-") {
			t.Fatalf("font %q licence %q is not OFL", family, entry.License)
		}
	}
}

func TestParseProvenanceValidationControls(t *testing.T) {
	readOK := func(path string) ([]byte, error) {
		return []byte("license text for " + path), nil
	}
	validDoc := `kit_version: 1
origin: http://lycaon.designkit/
icons:
  license: ISC
  license_file: licenses/Lucide-ISC.txt
fonts:
  - family: Inter
    file: fonts/Inter.woff2
    license: OFL-1.1
    license_file: licenses/OFL-inter.txt
    copyright: Copyright Inter
`
	t.Run("valid provenance document succeeds", func(t *testing.T) {
		byFamily, rows, err := parseProvenance([]byte(validDoc), readOK)
		testutil.FailErr(t, "valid provenance should parse", err)
		if len(rows) != 1 || byFamily["Inter"].File != "fonts/Inter.woff2" {
			t.Fatalf("unexpected parsed result: rows=%d map=%#v", len(rows), byFamily)
		}
	})

	for _, tc := range []struct {
		name     string
		yaml     string
		readFile func(string) ([]byte, error)
		wantErr  string
	}{
		{
			name:     "malformed yaml",
			yaml:     "kit_version: [unclosed",
			readFile: readOK,
			wantErr:  "parse provenance.yaml",
		},
		{
			name: "unsupported kit_version",
			yaml: `kit_version: 2
origin: http://lycaon.designkit/
icons:
  license: ISC
  license_file: licenses/Lucide-ISC.txt
fonts: []
`,
			readFile: readOK,
			wantErr:  "unsupported",
		},
		{
			name: "blank origin",
			yaml: `kit_version: 1
origin: "   "
icons:
  license: ISC
  license_file: licenses/Lucide-ISC.txt
fonts: []
`,
			readFile: readOK,
			wantErr:  "origin is required",
		},
		{
			name: "incomplete icon provenance",
			yaml: `kit_version: 1
origin: http://lycaon.designkit/
icons:
  license: ISC
  license_file: ""
fonts: []
`,
			readFile: readOK,
			wantErr:  "icon provenance is incomplete",
		},
		{
			name: "unreadable icon license file",
			yaml: validDoc,
			readFile: func(path string) ([]byte, error) {
				return nil, errors.New("missing " + path)
			},
			wantErr: "read icon license",
		},
		{
			name: "empty font family row",
			yaml: `kit_version: 1
origin: http://lycaon.designkit/
icons:
  license: ISC
  license_file: licenses/Lucide-ISC.txt
fonts:
  - family: "   "
    file: fonts/Inter.woff2
`,
			readFile: readOK,
			wantErr:  "empty font family",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := parseProvenance([]byte(tc.yaml), tc.readFile); err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			} else if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestLoadProvenanceFromControls(t *testing.T) {
	t.Run("read failure surfaces read provenance error", func(t *testing.T) {
		_, err := loadProvenanceFrom(func(path string) ([]byte, error) {
			return nil, errors.New("io failure: " + path)
		})
		if err == nil || !strings.Contains(err.Error(), "read provenance.yaml") {
			t.Fatalf("expected read provenance.yaml error, got %v", err)
		}
	})

	t.Run("parse failure propagates validation error", func(t *testing.T) {
		_, err := loadProvenanceFrom(func(path string) ([]byte, error) {
			return []byte("kit_version: 99\n"), nil
		})
		if err == nil || !strings.Contains(err.Error(), "unsupported") {
			t.Fatalf("expected unsupported kit_version error, got %v", err)
		}
	})

	t.Run("embedded provenance loads cleanly", func(t *testing.T) {
		byFamily, err := loadProvenanceFrom(readEmbedded)
		testutil.FailErr(t, "loadProvenanceFrom(readEmbedded) failed", err)
		if len(byFamily) != len(GetCatalog().Fonts) {
			t.Fatalf("got %d provenance entries, want %d", len(byFamily), len(GetCatalog().Fonts))
		}
	})
}
