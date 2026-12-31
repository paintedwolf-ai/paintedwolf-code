package main

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/theme"
)

func TestAuthorSchemaOpacityMatchesCompilerPlanes(t *testing.T) {
	t.Parallel()

	raw, err := authorSchema()
	testutil.FailErr(t, "generate author schema", err)

	var doc struct {
		Properties struct {
			Tokens struct {
				Properties map[string]struct {
					Pattern string `json:"pattern"`
				} `json:"properties"`
			} `json:"tokens"`
		} `json:"properties"`
	}
	testutil.FailErr(t, "unmarshal author schema", json.Unmarshal(raw, &doc))

	wantOpaque := []string{
		"background",
		"surface-chrome",
		"surface-offset",
		"surface-raised",
	}
	var gotOpaque []string
	for id, prop := range doc.Properties.Tokens.Properties {
		if prop.Pattern == opaqueColorPattern {
			gotOpaque = append(gotOpaque, id)
		}
	}
	slices.Sort(gotOpaque)
	if !slices.Equal(gotOpaque, wantOpaque) {
		t.Fatalf("opaque schema tokens = %v, want %v", gotOpaque, wantOpaque)
	}

	baseTokens := func() map[string]string {
		return map[string]string{
			"background":      "#ffffff",
			"text":            "#1c1b1a",
			"accent":          "#b85c38",
			"danger":          "#c2453f",
			"warning":         "#c97a00",
			"status-positive": "#5d7a55",
		}
	}

	for _, plane := range wantOpaque {
		t.Run("opaque_"+plane, func(t *testing.T) {
			t.Parallel()
			pat := doc.Properties.Tokens.Properties[plane].Pattern
			re, err := regexp.Compile(pat)
			testutil.FailErr(t, "compile pattern for "+plane, err)

			for _, valid := range []string{
				"#ffffff",
				"#FFFFFF",
				"#FEFEFE",
				"#ffffffFf",
				"#fffffffF",
				"#ffffffFF",
				"#ffffffff",
				"#FFFFFFff",
				"#FFFFFFFf",
				"#FFFFFFfF",
				"#FFFFFFFF",
			} {
				if !re.MatchString(valid) {
					t.Fatalf("schema pattern %q rejected valid opaque %s=%q", pat, plane, valid)
				}
				tokens := baseTokens()
				tokens[plane] = valid
				if _, err := theme.Compile(theme.Declaration{
					Name:       "Opacity Check",
					Appearance: theme.AppearanceLight,
					Tokens:     tokens,
				}); err != nil {
					t.Fatalf("Compile rejected valid opaque %s=%q: %v", plane, valid, err)
				}
			}

			for _, translucent := range []string{"#ffffff80", "#ffffff00", "#fffffffe", "#FFFFFF80", "#FFFFFFFE"} {
				if re.MatchString(translucent) {
					t.Fatalf("schema pattern %q admitted translucent %s=%q", pat, plane, translucent)
				}
				tokens := baseTokens()
				tokens[plane] = translucent
				_, err := theme.Compile(theme.Declaration{
					Name:       "Opacity Check",
					Appearance: theme.AppearanceLight,
					Tokens:     tokens,
				})
				var faults *theme.FaultsError
				if !errors.As(err, &faults) {
					t.Fatalf("Compile(%s=%q) err = %v, want *theme.FaultsError", plane, translucent, err)
				}
				wantField := "tokens." + plane
				found := false
				for _, f := range faults.Faults {
					if f.Field == wantField {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("Compile(%s=%q) faults = %v, want field %s", plane, translucent, faults.Faults, wantField)
				}
			}
		})
	}

	t.Run("non_opaque_selection_supports_alpha", func(t *testing.T) {
		t.Parallel()
		pat := doc.Properties.Tokens.Properties["selection"].Pattern
		if pat != colorPattern {
			t.Fatalf("selection pattern = %q, want %q", pat, colorPattern)
		}
		re, err := regexp.Compile(pat)
		testutil.FailErr(t, "compile selection pattern", err)
		for _, sample := range []string{"#005fcc33", "#005FCC33"} {
			if !re.MatchString(sample) {
				t.Fatalf("selection pattern %q rejected translucent hex %q", pat, sample)
			}
			tokens := baseTokens()
			tokens["selection"] = sample
			if _, err := theme.Compile(theme.Declaration{
				Name:       "Alpha Selection",
				Appearance: theme.AppearanceLight,
				Tokens:     tokens,
			}); err != nil {
				t.Fatalf("Compile rejected translucent selection %q: %v", sample, err)
			}
		}
	})
}
