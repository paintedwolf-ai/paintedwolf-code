package rejectinventory

import (
	"fmt"
	"reflect"
	"runtime"
	"slices"
)

// Witness records one observed refusal: the typed decision that denied the
// call, the inputs it was decided on, and the receipt the call settled with.
type Witness struct {
	Tool      string
	Recipient string
	State     string
	// Decision is the producer identity of the typed admission decision.
	Decision     string
	Inputs       map[string]any
	Code         string
	FailureClass string
	Disposition  string
	Status       string
	Invoked      bool
}

// DecisionIdentity returns the producer identity the inventory gives a
// package-level decision function.
func DecisionIdentity(fn any) string {
	return runtime.FuncForPC(reflect.ValueOf(fn).Pointer()).Name()
}

// MethodIdentity returns the producer identity the inventory gives a method
// on recv's Go type, matching go/types.Func.FullName().
func MethodIdentity(recv any, method string) string {
	t := reflect.TypeOf(recv)
	if t.Kind() == reflect.Pointer {
		elem := t.Elem()
		return fmt.Sprintf("(*%s.%s).%s", elem.PkgPath(), elem.Name(), method)
	}
	return fmt.Sprintf("(%s.%s).%s", t.PkgPath(), t.Name(), method)
}

// Finding is one authority site no witness covers.
type Finding struct {
	Site   Site
	Detail string
}

func (f Finding) String() string {
	return fmt.Sprintf("%s in %s via %s %v: %s", f.Site.Location(), f.Site.Func, f.Site.Target, f.Site.Codes, f.Detail)
}

// UnwitnessedDecisions returns every authority site that no
// witness reaches. A witness covers a site only when its code is one the site
// emits and its decision is a producer on one of the site's decision routes,
// so evidence for another emitter of the same code does not count.
func UnwitnessedDecisions(inv Inventory, witnesses []Witness) []Finding {
	var out []Finding
	for _, site := range inv.Sites {
		if !site.Authority {
			continue
		}
		if !witnessed(site, witnesses) {
			out = append(out, Finding{Site: site, Detail: "no witness records this decision: " + describeRoutes(site)})
		}
	}
	return out
}

func witnessed(site Site, witnesses []Witness) bool {
	for _, w := range witnesses {
		if !slices.Contains(site.Codes, w.Code) {
			continue
		}
		for _, route := range site.Decisions {
			if slices.Contains(route.Producers(), w.Decision) {
				return true
			}
		}
	}
	return false
}

func describeRoutes(site Site) string {
	var out string
	for i, route := range site.Decisions {
		if i > 0 {
			out += "; "
		}
		out += fmt.Sprintf("route %s:%d inputs %v", route.Rel, route.Line, route.Producers())
	}
	return out
}

// Source selects the enclosing function and the function it calls or carrier it
// constructs. Code distinguishes refusals of the same form within a function.
type Source struct {
	Function string
	Target   string
	Code     string
}

// Verify requires every emission selected by this source to have a witness in
// its owning suite. A renamed or removed declaration must be reconciled.
func (src Source) Verify(inv Inventory, witnesses []Witness) error {
	found := false
	for _, site := range inv.Sites {
		if !site.Authority || site.Func != src.Function || site.Target != src.Target || !slices.Contains(site.Codes, src.Code) {
			continue
		}
		found = true
		if !witnessed(site, witnesses) {
			return fmt.Errorf("%s: %s via %s has no witness for %s", site.Location(), src.Function, src.Target, src.Code)
		}
	}
	if !found {
		return fmt.Errorf("no authority site in %s via %s for %s", src.Function, src.Target, src.Code)
	}
	return nil
}
