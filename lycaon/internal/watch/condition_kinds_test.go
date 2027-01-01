package watch

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/testutil/watchkindtest"
	"github.com/lycaon/lycaon/internal/watchkind"
)

// declaredArguments is every condition argument any kind declares.
func declaredArguments(t testing.TB) []string {
	t.Helper()
	var out []string
	for _, name := range watchkindtest.Names(t) {
		k, _ := watchkind.Lookup(name)
		for _, arg := range k.Arguments {
			if !slices.Contains(out, arg) {
				out = append(out, arg)
			}
		}
	}
	slices.Sort(out)
	return out
}

// conditionWithArgument returns a condition of kind whose field for the
// named wire argument holds a non-empty value.
func conditionWithArgument(t *testing.T, kind, argument string) awaitstore.Condition {
	t.Helper()
	cond := awaitstore.Condition{Kind: kind}
	v := reflect.ValueOf(&cond).Elem()
	for i := 0; i < v.NumField(); i++ {
		tag, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("json"), ",")
		if tag != argument {
			continue
		}
		f := v.Field(i)
		switch f.Kind() {
		case reflect.String:
			f.SetString("value")
		case reflect.Slice:
			f.Set(reflect.Append(f, reflect.ValueOf("value")))
		case reflect.Bool:
			f.SetBool(true)
		case reflect.Int, reflect.Int64:
			f.SetInt(1)
		case reflect.Uint16:
			f.SetUint(1)
		case reflect.Pointer:
			f.Set(reflect.New(f.Type().Elem()))
		default:
			t.Fatalf("argument %s has unhandled field kind %s", argument, f.Kind())
		}
		return cond
	}
	t.Fatalf("awaitstore.Condition has no field for argument %q", argument)
	return cond
}

func TestEveryConditionKindPropertyReachesItsConsumers(t *testing.T) {
	arguments := append(declaredArguments(t), "kind")
	for _, name := range watchkindtest.Names(t) {
		k, _ := watchkind.Lookup(name)
		bare := []awaitstore.Condition{{Kind: name}}

		if got := hasStandingTimer(bare); got != k.Scheduled {
			t.Errorf("%s: scheduled consumer %v, declared %v", name, got, k.Scheduled)
		}
		if got := hasStandingSourceCondition(bare); got != k.SourceBacked {
			t.Errorf("%s: source-backed consumer %v, declared %v", name, got, k.SourceBacked)
		}
		reg := Registration{Owner: SessionOwner("session"), Conditions: bare, Lifecycle: Lifecycle{State: StateLive}}
		if got := IsAgentWatchKeepable(reg); got != k.Standing {
			t.Errorf("%s: keepable %v, standing declared %v", name, got, k.Standing)
		}
		if _, hasRule := standingOverlapRules[name]; hasRule != k.Standing {
			t.Errorf("%s: overlap rule present %v, standing declared %v", name, hasRule, k.Standing)
		}
		if got := isTerminalCondition(bare[0]); got != k.OneShot {
			t.Errorf("%s: bare condition terminal %v, one_shot declared %v", name, got, k.OneShot)
		}
		for _, arg := range k.Arguments {
			want := k.OneShot || arg == k.OneShotWith
			if got := isTerminalCondition(conditionWithArgument(t, name, arg)); got != want {
				t.Errorf("%s with %s: terminal %v, want %v", name, arg, got, want)
			}
		}
		if k.Watch {
			for _, arg := range arguments {
				err := checkAllowedConditionKeys("conditions.0", name, map[string]any{arg: true})
				if want := arg == "kind" || slices.Contains(k.Arguments, arg); (err == nil) != want {
					t.Errorf("%s accepts %s = %v, declared %v", name, arg, err == nil, want)
				}
			}
		}
	}
	for kind := range standingOverlapRules {
		if _, ok := watchkind.Lookup(kind); !ok {
			t.Errorf("overlap rule for undeclared kind %s", kind)
		}
	}
	if isTerminalCondition(awaitstore.Condition{Kind: "undeclared_kind"}) {
		t.Error("an undeclared kind is terminal")
	}
}

func TestToolAndStandingWatchesValidateRefsAndPathsAlike(t *testing.T) {
	auth := Authority{Roots: []WatchRootGrant{{RootID: "r1", Label: "main", Path: t.TempDir()}}}
	refPrefixes := []string{"", "refs/", "refs/heads/", "heads/", "/refs/"}
	refNames := []string{"", "main", "a..b", "a//b", "x.lock", "x/", "a b", "a~1", "a^", "a:b", "a?", "a*", "a[", `a\b`, "a@{0}", "release/1.0"}
	for _, prefix := range refPrefixes {
		for _, name := range refNames {
			ref := prefix + name
			_, toolErr := parseGitRefCondition("c", map[string]any{"root": "main", "ref": ref})
			_, standingErr := validateStandingCondition("c", awaitstore.Condition{Kind: "git_ref", Root: "main", Ref: ref}, auth, "UTC", nil, time.Time{})
			if (toolErr == nil) != (standingErr == nil) {
				t.Errorf("ref %q: tool accepts %v, standing accepts %v", ref, toolErr == nil, standingErr == nil)
			}
		}
	}
	pathHeads := []string{"", ".", "..", "/", "./", "../", "a/", `a\`}
	pathTails := []string{"", "b", "..", "../b", "b/..", "b/../.."}
	for _, head := range pathHeads {
		for _, tail := range pathTails {
			rel := head + tail
			if strings.TrimSpace(rel) == "" {
				continue
			}
			_, toolErr := parseFileChangeCondition("c", map[string]any{"root": "main", "path": rel})
			_, standingErr := validateStandingCondition("c", awaitstore.Condition{Kind: "file_change", Root: "main", Path: rel}, auth, "UTC", nil, time.Time{})
			if (toolErr == nil) != (standingErr == nil) {
				t.Errorf("path %q: tool accepts %v, standing accepts %v", rel, toolErr == nil, standingErr == nil)
			}
		}
	}
}

func TestDeclaredCalendarDaysReachBothWatchSchedules(t *testing.T) {
	t.Parallel()
	declared := []string{"every_day", "weekdays"}
	for wd := time.Sunday; wd <= time.Saturday; wd++ {
		declared = append(declared, strings.ToLower(wd.String()))
	}
	for _, day := range declared {
		days, err := parseCalendarDays("days", []any{day})
		if err != nil {
			t.Fatalf("parse calendar day %q: %v", day, err)
		}
		standing, err := normalizeStandingCalendar("calendar", awaitstore.CalendarSpec{Days: []string{day}, Times: []string{"09:00"}})
		if err != nil {
			t.Fatalf("normalize standing day %q: %v", day, err)
		}
		for wd := time.Sunday; wd <= time.Saturday; wd++ {
			want := day == "every_day" || day == "weekdays" && wd != time.Saturday && wd != time.Sunday || day == strings.ToLower(wd.String())
			if calendarMatchesWeekday(days, wd) != want || calendarMatchesWeekday(standing.Days, wd) != want {
				t.Errorf("day %q on %v, want match %t", day, wd, want)
			}
		}
	}
}
