package argdiag

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

// FaultKind names how a value departs from its form.
type FaultKind string

const (
	FaultNotJSON     FaultKind = "not_json"
	FaultType        FaultKind = "type"
	FaultMissing     FaultKind = "missing"
	FaultUnknown     FaultKind = "unknown"
	FaultNotAllowed  FaultKind = "not_allowed"
	FaultTooLong     FaultKind = "too_long"
	FaultTooShort    FaultKind = "too_short"
	FaultTooMany     FaultKind = "too_many"
	FaultTooFew      FaultKind = "too_few"
	FaultTooLarge    FaultKind = "too_large"
	FaultTooSmall    FaultKind = "too_small"
	FaultTwice       FaultKind = "twice"
	FaultPattern     FaultKind = "pattern"
	FaultNoForm      FaultKind = "no_form"
	FaultOneRequired FaultKind = "one_required"
	FaultOther       FaultKind = "other"
)

// Fault is one thing that is wrong with a row.
type Fault struct {
	Kind FaultKind
	// Field is the dotted path of the value, and empty for the row itself.
	Field string
	// Column is the column that Field is in. A fault of the row has none.
	Column string
	// Names are members that are missing or unknown.
	Names []string
	// Got and Want are types of a FaultType. Limit bounds the Size of a value.
	Got         string
	Want        []string
	Size, Limit string
	// Defect is where a text stops being JSON.
	Defect Defect
}

// JSONFault says why the text of a column is no JSON value.
func JSONFault(column, text string) Fault {
	return Fault{Kind: FaultNotJSON, Field: column, Column: column, Defect: readLenientJSON(text).Defect}
}

// ReadJSON decodes a text that holds one JSON value and nothing else.
func ReadJSON(text string) (any, bool) {
	var value any
	if decodeJSONWithNumbers(text, &value) != nil {
		return nil, false
	}
	return value, true
}

// Faults lists everything that is wrong with a row. Where a value can take one of
// several forms, they are about the form its author meant, if the value tells.
func Faults(err *jsonschema.ValidationError) []Fault {
	var out []Fault
	var visit func(*jsonschema.ValidationError)
	visit = func(e *jsonschema.ValidationError) {
		switch e.ErrorKind.(type) {
		case *kind.AnyOf, *kind.OneOf:
			if names := oneRequired(e); names != nil {
				out = append(out, faultAt(e, Fault{Kind: FaultOneRequired, Names: names}))
				return
			}
			meant := meantForm(e)
			if meant == nil {
				out = append(out, faultAt(e, Fault{Kind: FaultNoForm}))
				return
			}
			visit(meant)
			return
		}
		for _, cause := range e.Causes {
			visit(cause)
		}
		if len(e.Causes) == 0 {
			out = append(out, faultOf(e))
		}
	}
	visit(err)
	return out
}

// meantForm is the one alternative whose fixed texts the value has.
func meantForm(e *jsonschema.ValidationError) *jsonschema.ValidationError {
	var meant []*jsonschema.ValidationError
	for _, branch := range e.Causes {
		if !deniesForm(branch, len(e.InstanceLocation)) {
			meant = append(meant, branch)
		}
	}
	if len(meant) != 1 {
		return nil
	}
	return meant[0]
}

// deniesForm reports whether a branch fails for the type of the value or for one
// of its own members that takes a single text, which is what tells forms apart.
func deniesForm(e *jsonschema.ValidationError, depth int) bool {
	switch k := e.ErrorKind.(type) {
	case *kind.Type:
		if len(e.InstanceLocation) == depth {
			return true
		}
	case *kind.Enum:
		if len(e.InstanceLocation) == depth+1 && len(k.Want) == 1 {
			return true
		}
	}
	return slices.ContainsFunc(e.Causes, func(cause *jsonschema.ValidationError) bool { return deniesForm(cause, depth) })
}

// oneRequired names the members of which a value lacks every one, when that is
// all its alternatives ask for.
func oneRequired(e *jsonschema.ValidationError) []string {
	var names []string
	for _, branch := range e.Causes {
		for len(branch.Causes) == 1 {
			branch = branch.Causes[0]
		}
		required, ok := branch.ErrorKind.(*kind.Required)
		if !ok || len(branch.Causes) > 0 || len(branch.InstanceLocation) != len(e.InstanceLocation) {
			return nil
		}
		names = append(names, required.Missing...)
	}
	return names
}

func faultAt(e *jsonschema.ValidationError, f Fault) Fault {
	f.Field = SchemaIssue{Path: e.InstanceLocation}.Field()
	if len(e.InstanceLocation) > 0 {
		f.Column = e.InstanceLocation[0]
	}
	return f
}

func faultOf(e *jsonschema.ValidationError) Fault {
	sized := func(name FaultKind, got, want int) Fault {
		return faultAt(e, Fault{Kind: name, Size: strconv.Itoa(got), Limit: strconv.Itoa(want)})
	}
	switch k := e.ErrorKind.(type) {
	case *kind.MaxLength:
		return sized(FaultTooLong, k.Got, k.Want)
	case *kind.MinLength:
		return sized(FaultTooShort, k.Got, k.Want)
	case *kind.MaxItems:
		return sized(FaultTooMany, k.Got, k.Want)
	case *kind.MinItems:
		return sized(FaultTooFew, k.Got, k.Want)
	case *kind.Maximum:
		return faultAt(e, Fault{Kind: FaultTooLarge, Size: k.Got.RatString(), Limit: k.Want.RatString()})
	case *kind.Minimum:
		return faultAt(e, Fault{Kind: FaultTooSmall, Size: k.Got.RatString(), Limit: k.Want.RatString()})
	case *kind.Required:
		return faultAt(e, Fault{Kind: FaultMissing, Names: slices.Clone(k.Missing)})
	case *kind.AdditionalProperties:
		return faultAt(e, Fault{Kind: FaultUnknown, Names: slices.Sorted(slices.Values(k.Properties))})
	case *kind.Type:
		return faultAt(e, Fault{Kind: FaultType, Got: k.Got, Want: slices.Clone(k.Want)})
	case *kind.Enum:
		want := make([]string, len(k.Want))
		for i, value := range k.Want {
			want[i] = fmt.Sprint(value)
		}
		return faultAt(e, Fault{Kind: FaultNotAllowed, Want: want})
	case *kind.UniqueItems:
		return faultAt(e, Fault{Kind: FaultTwice})
	case *kind.Pattern:
		return faultAt(e, Fault{Kind: FaultPattern, Want: []string{k.Want}})
	}
	return faultAt(e, Fault{Kind: FaultOther, Want: []string{strings.Join(e.ErrorKind.KeywordPath(), "/")}})
}

// NeedsColumns reports a fault of the row itself that names no column to correct,
// so that only the columns the row may have explain it.
func NeedsColumns(faults []Fault) bool {
	return slices.ContainsFunc(faults, func(fault Fault) bool {
		return fault.Column == "" && (fault.Kind == FaultUnknown || len(fault.Names) == 0)
	})
}

// Columns names the columns that faults are about, each once: where the row lacks
// columns, those.
func Columns(faults []Fault) []string {
	var out []string
	for _, fault := range faults {
		names := []string{fault.Column}
		if fault.Column == "" {
			names = fault.Names
			if fault.Kind == FaultUnknown {
				names = nil
			}
		}
		for _, name := range names {
			if !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	return out
}
