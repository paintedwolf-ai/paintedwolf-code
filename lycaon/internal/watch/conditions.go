package watch

import (
	"fmt"
	"path"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/hostzone"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/watchkind"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	calendarEveryDay = "every_day"
	calendarWeekdays = "weekdays"
)

func calendarDayGroup(day string) bool {
	return day == calendarEveryDay || day == calendarWeekdays
}

func conditionNeedsRootGrant(kind string) bool {
	return watchkind.Is(kind, watchkind.IsSourceBacked)
}

// NeedsRootGrant reports whether any condition reads a granted root, so the
// owner's current roots must cover the registration.
func (r Registration) NeedsRootGrant() bool { return hasStandingSourceCondition(r.Conditions) }

func conditionStandingEligible(kind string) bool {
	return watchkind.Is(kind, watchkind.IsStanding)
}

// standingConditionKindList renders the standing-eligible kinds for rejection reasons.
func standingConditionKindList() string {
	kinds := watchkind.Matching(watchkind.IsStanding)
	if len(kinds) < 2 {
		return strings.Join(kinds, "")
	}
	return strings.Join(kinds[:len(kinds)-1], ", ") + ", or " + kinds[len(kinds)-1]
}

func calendarWeekday(day string) bool {
	for weekday := time.Sunday; weekday <= time.Saturday; weekday++ {
		if day == strings.ToLower(weekday.String()) {
			return true
		}
	}
	return false
}

func invalidField(field, msg string) error {
	return &ValidationError{Code: policycode.WatchConditionInvalid, Field: field, Fields: []string{field}, Message: msg}
}

func invalidDraft(msg string, fields ...string) error {
	primary := "standing"
	if len(fields) > 0 && fields[0] != "" {
		primary = fields[0]
	}
	return &ValidationError{Code: policycode.WatchDraftInvalid, Field: primary, Fields: fields, Message: msg}
}

// parseStandingConditions reads the conditions of a proposed standing watch. A
// chat without a folder has no source to watch.
func parseStandingConditions(raw any, now, effectiveExpiry time.Time, roots []projectroot.RootRef) ([]awaitstore.Condition, error) {
	items, ok := raw.([]any)
	if !ok || len(items) < api.AgentWatchConditionsMinItems || len(items) > api.AgentWatchConditionsMaxItems {
		return nil, invalidField("conditions", fmt.Sprintf("conditions must be an array of %d to %d objects", api.AgentWatchConditionsMinItems, api.AgentWatchConditionsMaxItems))
	}
	rootless := len(nonOutsideRoots(roots)) == 0 && len(roots) > 0
	out := make([]awaitstore.Condition, 0, len(items))
	for i, item := range items {
		prefix := fmt.Sprintf("conditions.%d", i)
		obj, ok := item.(map[string]any)
		if !ok {
			return nil, invalidField(prefix, "each condition must be an object")
		}
		kind, ok := obj["kind"].(string)
		kind = strings.TrimSpace(kind)
		if !ok || kind == "" {
			return nil, invalidField(prefix+".kind", "condition kind is required")
		}
		if rootless && watchkind.Is(kind, watchkind.IsSourceBacked) {
			return nil, invalidField(prefix+".kind", fmt.Sprintf("%s needs a folder in the chat", kind))
		}
		cond, err := parseStandingCondition(prefix, kind, obj, now, effectiveExpiry)
		if err != nil {
			return nil, err
		}
		out = append(out, cond)
	}
	return out, nil
}

func parseStandingCondition(prefix, kind string, obj map[string]any, now, effectiveExpiry time.Time) (awaitstore.Condition, error) {
	if err := checkAllowedConditionKeys(prefix, kind, obj); err != nil {
		return awaitstore.Condition{}, err
	}
	switch kind {
	case "file_change":
		return parseFileChangeCondition(prefix, obj)
	case "git_ref":
		return parseGitRefCondition(prefix, obj)
	case "timer":
		return parseTimerCondition(prefix, obj, now, effectiveExpiry)
	default:
		return awaitstore.Condition{}, invalidField(prefix+".kind", "a standing watch takes file_change, git_ref or timer")
	}
}

func checkAllowedConditionKeys(prefix, kind string, obj map[string]any) error {
	for k := range obj {
		if k != "kind" && !watchkind.Accepts(kind, k) {
			return invalidField(prefix+"."+k, fmt.Sprintf("%s does not accept %s", kind, k))
		}
	}
	return nil
}

func parseFileChangeCondition(prefix string, obj map[string]any) (awaitstore.Condition, error) {
	rootLabel, err := rootSelector(prefix+".root", obj["root"])
	if err != nil {
		return awaitstore.Condition{}, err
	}
	relPath, err := cleanRelativeWatchPath(prefix+".path", obj["path"], true)
	if err != nil {
		return awaitstore.Condition{}, err
	}
	cond := awaitstore.Condition{Kind: "file_change", Root: rootLabel, Path: relPath}
	if rawGlob, present := obj["glob"]; present {
		globStr, ok := rawGlob.(string)
		globStr = strings.TrimSpace(globStr)
		if !ok || globStr == "" || utf8.RuneCountInString(globStr) > 256 || strings.HasPrefix(globStr, "/") || strings.Contains(globStr, "..") {
			return awaitstore.Condition{}, invalidField(prefix+".glob", "glob must be a root-relative pattern of at most 256 characters")
		}
		cond.Glob = globStr
	}
	if rawOwn, present := obj["include_own"]; present {
		own, ok := rawOwn.(bool)
		if !ok {
			return awaitstore.Condition{}, invalidField(prefix+".include_own", "include_own must be a boolean")
		}
		cond.IncludeOwn = own
	}
	return cond, nil
}

func parseGitRefCondition(prefix string, obj map[string]any) (awaitstore.Condition, error) {
	rootLabel, err := rootSelector(prefix+".root", obj["root"])
	if err != nil {
		return awaitstore.Condition{}, err
	}
	ref, ok := obj["ref"].(string)
	ref = strings.Trim(ref, " \t\r\n")
	if !ok || !git.FullReference(ref) {
		return awaitstore.Condition{}, invalidField(prefix+".ref", "git_ref requires a full ref name beginning with refs/")
	}
	return awaitstore.Condition{Kind: "git_ref", Root: rootLabel, Ref: ref}, nil
}

func parseTimerCondition(prefix string, obj map[string]any, now, effectiveExpiry time.Time) (awaitstore.Condition, error) {
	_, hasDelay := obj["delay_ms"]
	_, hasAt := obj["at"]
	_, hasCal := obj["calendar"]
	modes := 0
	for _, set := range []bool{hasDelay, hasAt, hasCal} {
		if set {
			modes++
		}
	}
	if modes != 1 {
		return awaitstore.Condition{}, invalidField(prefix, "timer requires exactly one of delay_ms, at, or calendar")
	}
	if hasDelay {
		if _, hasTZ := obj["time_zone"]; hasTZ {
			return awaitstore.Condition{}, invalidField(prefix+".time_zone", "time_zone is not accepted with delay_ms")
		}
		delay, ok := awaitstore.ConditionInteger(obj["delay_ms"])
		maxDelay := effectiveExpiry.Sub(now).Milliseconds()
		if !ok || delay < 1000 || delay > maxDelay || time.Duration(delay)*time.Millisecond >= effectiveExpiry.Sub(now) {
			return awaitstore.Condition{}, invalidField(prefix+".delay_ms", "delay_ms must be at least 1000 and fire before expires_at")
		}
		return awaitstore.Condition{Kind: "timer", DelayMS: delay}, nil
	}
	tzName, loc, err := resolveTimerLocation(prefix+".time_zone", obj["time_zone"])
	if err != nil {
		return awaitstore.Condition{}, err
	}
	if hasAt {
		atStr, ok := obj["at"].(string)
		atStr = strings.TrimSpace(atStr)
		parsedAt, parseErr := resolveCivilMinute(atStr, loc)
		if !ok || parseErr != nil {
			return awaitstore.Condition{}, invalidField(prefix+".at", "timer.at must be local YYYY-MM-DDTHH:MM to the minute")
		}
		if !parsedAt.After(now) || !parsedAt.Before(effectiveExpiry) {
			return awaitstore.Condition{}, invalidField(prefix+".at", "timer.at must be in the future and before effective expires_at")
		}
		return awaitstore.Condition{Kind: "timer", At: atStr, TimeZone: tzName}, nil
	}
	calSpec, err := parseCalendarSpec(prefix+".calendar", obj["calendar"])
	if err != nil {
		return awaitstore.Condition{}, err
	}
	return awaitstore.Condition{Kind: "timer", Calendar: calSpec, TimeZone: tzName}, nil
}

func resolveTimerLocation(field string, raw any) (string, *time.Location, error) {
	tz, ok := raw.(string)
	if raw != nil && (!ok || strings.TrimSpace(tz) == "" || strings.EqualFold(strings.TrimSpace(tz), "Local")) {
		return "", nil, invalidField(field, "time_zone must be a valid IANA time zone name")
	}
	tz = hostzone.Resolve(tz)
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return "", nil, invalidField(field, fmt.Sprintf("unknown IANA time_zone %q", tz))
	}
	return tz, loc, nil
}

func parseCalendarSpec(prefix string, raw any) (*awaitstore.CalendarSpec, error) {
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, invalidField(prefix, "calendar must be an object with days and times")
	}
	for k := range obj {
		if k != "days" && k != "times" {
			return nil, invalidField(prefix+"."+k, "calendar accepts only days and times")
		}
	}
	days, err := parseCalendarDays(prefix+".days", obj["days"])
	if err != nil {
		return nil, err
	}
	times, err := parseCalendarTimes(prefix+".times", obj["times"])
	if err != nil {
		return nil, err
	}
	return &awaitstore.CalendarSpec{Days: days, Times: times}, nil
}

func parseCalendarDays(field string, raw any) ([]string, error) {
	items, ok := raw.([]any)
	if !ok || len(items) == 0 || len(items) > 7 {
		return nil, invalidField(field, "days must list 1 to 7 entries")
	}
	out := make([]string, 0, len(items))
	seen := map[string]bool{}
	for _, item := range items {
		d, ok := item.(string)
		d = strings.ToLower(strings.TrimSpace(d))
		if !ok || d == "" {
			return nil, invalidField(field, "each day must be a string")
		}
		if calendarDayGroup(d) {
			if len(items) != 1 {
				return nil, invalidField(field, d+" cannot be combined with other day entries")
			}
			return []string{d}, nil
		}
		if !calendarWeekday(d) {
			return nil, invalidField(field, fmt.Sprintf("invalid weekday %q", d))
		}
		if seen[d] {
			return nil, invalidField(field, fmt.Sprintf("duplicate weekday %q", d))
		}
		seen[d] = true
		out = append(out, d)
	}
	return out, nil
}

func parseCalendarTimes(field string, raw any) ([]string, error) {
	items, ok := raw.([]any)
	if !ok || len(items) == 0 || len(items) > 8 {
		return nil, invalidField(field, "times must list 1 to 8 HH:MM entries")
	}
	out := make([]string, 0, len(items))
	seen := map[string]bool{}
	for _, item := range items {
		tm, ok := item.(string)
		tm = strings.TrimSpace(tm)
		if !ok || !isValidHHMM(tm) {
			return nil, invalidField(field, "each time must be HH:MM (00:00..23:59)")
		}
		if seen[tm] {
			return nil, invalidField(field, fmt.Sprintf("duplicate time %q", tm))
		}
		seen[tm] = true
		out = append(out, tm)
	}
	sort.Strings(out)
	return out, nil
}

// newStandingDraft checks the text of a proposal. prefix stands before the name
// of a refused field.
func newStandingDraft(name, prompt, prefix string) (*StandingDraft, error) {
	name, prompt = strings.TrimSpace(name), strings.TrimSpace(prompt)
	if n := utf8.RuneCountInString(name); n < api.AgentStandingDraftNameMinLength || n > api.AgentStandingDraftNameMaxLength {
		return nil, invalidDraft(fmt.Sprintf("%sname must be %d to %d characters", prefix, api.AgentStandingDraftNameMinLength, api.AgentStandingDraftNameMaxLength), prefix+"name")
	}
	if n := utf8.RuneCountInString(prompt); n < api.AgentStandingDraftPromptMinLength || n > api.AgentStandingDraftPromptMaxLength {
		return nil, invalidDraft(fmt.Sprintf("%sprompt must be %d to %d characters", prefix, api.AgentStandingDraftPromptMinLength, api.AgentStandingDraftPromptMaxLength), prefix+"prompt")
	}
	return &StandingDraft{Name: name, Prompt: prompt}, nil
}

func nonOutsideRoots(roots []projectroot.RootRef) []projectroot.RootRef {
	var out []projectroot.RootRef
	for _, r := range roots {
		if !r.Outside {
			out = append(out, r)
		}
	}
	return out
}

func rootSelector(field string, raw any) (string, error) {
	label, ok := raw.(string)
	if !ok || strings.TrimSpace(label) == "" {
		return "", invalidField(field, "root label is required")
	}
	return label, nil
}

func cleanRelativeWatchPath(field string, raw any, allowDot bool) (string, error) {
	p, ok := raw.(string)
	p = strings.TrimSpace(p)
	if !ok || p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") {
		return "", invalidField(field, "path must be a non-empty root-relative path")
	}
	cleaned := path.Clean(p)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || (!allowDot && cleaned == ".") {
		return "", invalidField(field, "path must stay within the declared root")
	}
	return cleaned, nil
}
