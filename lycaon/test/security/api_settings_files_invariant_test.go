package security

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	openapi "github.com/lycaon/lycaon/test/openapi"
	"github.com/lycaon/lycaon/test/wiring"
)

// settingsFileCase edits one settings file in the app and by hand.
type settingsFileCase struct {
	path    string
	project bool
	file    string
	// save and again are two app saves of different settings.
	save, again string
	// hand is what the person writes into the file between the two.
	hand map[string]any
	// shown is where the settings answer shows the hand edit, and its value.
	shown []string
	want  any
	// list names the whole list `again` replaces, by the version of the answer.
	list string
}

func settingsFileCases(provider string) []settingsFileCase {
	model := fmt.Sprintf(`{"provider_id":%q,"model":%q}`, provider, TestProviderModel)
	handRule := []any{map[string]any{"category": "command", "pattern": "hand *", "effect": "ask"}}
	handModel := map[string]any{"provider_id": provider, "model": "by-hand"}
	policy := settingsFileCase{
		path: "/v1/settings/model-policy", file: settingsoverlay.BasenameModelPolicy,
		save: `{"coordinator":` + model + `}`, hand: map[string]any{
			"lite": handModel, "agent_pool": map[string]any{"selection": "first", "models": []any{handModel}},
		},
		shown: []string{"lite", "model"}, want: "by-hand",
		list: "lists_version", again: `{"agent_pool":{"selection":"first","models":[` + model + `]}}`,
	}
	review := settingsFileCase{
		path: "/v1/settings/review", file: settingsoverlay.BasenameReview,
		save: `{"review_paths":[{"path":"app/**"}]}`, hand: map[string]any{"review_paths": []any{map[string]any{"path": "hand/**"}}},
		shown: []string{"review_paths", "0", "path"}, want: "hand/**",
		list: "review_paths_version", again: `{"review_paths":[{"path":"hand/**"},{"path":"again/**"}]}`,
	}
	approvals := settingsFileCase{
		path: "/v1/settings/approvals", file: settingsoverlay.BasenameApprovals,
		save: `{"approval_posture":"strict"}`, hand: map[string]any{"rules": handRule},
		shown: []string{"rules", "0", "pattern"}, want: "hand *", again: `{"ai_rationale_enabled":false}`,
	}
	inProject := func(c settingsFileCase) settingsFileCase { c.project = true; return c }
	return []settingsFileCase{
		policy, inProject(policy), review, inProject(review), approvals, inProject(approvals),
		{
			path: "/v1/settings/limits", file: settingsoverlay.BasenameLimits,
			save: `{"max_iterations":41}`, hand: map[string]any{"overlay_promote_max_iterations": 42},
			shown: []string{"overlay_promote_max_iterations"}, want: 42.0, again: `{"coordinator_loop":false}`,
		},
		{
			path: "/v1/settings/limits", project: true, file: settingsoverlay.BasenameLimits,
			save: `{"spend_ceiling_enabled":true,"session_spend_ceiling_nano_usd":1000000000}`, hand: map[string]any{"spend_warning_ratio": 0.5},
			shown: []string{"spend_warning_ratio"}, want: 0.5, again: `{"spend_soft_stop":false}`,
		},
		{
			path: "/v1/settings/verify", project: true, file: settingsoverlay.BasenameVerify,
			save: `{"test":"make app"}`, hand: map[string]any{"test": "make hand"}, shown: []string{"test"}, want: "make hand",
		},
		{
			path: "/v1/settings/file-summaries", file: "file-summaries.yaml",
			save: `{"enabled":false}`, hand: map[string]any{"enabled": true}, shown: []string{"enabled"}, want: true,
		},
		{
			path: "/v1/settings/power", file: "power.yaml",
			save: `{"keep_awake_while_working":true}`, hand: map[string]any{"keep_awake_while_working": false},
			shown: []string{"keep_awake_while_working"}, want: false,
		},
		{
			path: "/v1/settings/security-scanners", file: "security-scanners.yaml",
			save: `{"enabled":false}`, hand: map[string]any{"source_verify": "content"},
			shown: []string{"source_verify"}, want: "content", again: `{"enabled":true}`,
		},
		{
			path: "/v1/settings/pricing", file: "pricing.yaml",
			save: `{"cost_tracking_enabled":false}`, hand: map[string]any{"sources": []any{map[string]any{"id": "litellm", "enabled": true}}},
			shown: []string{"sources", "1", "enabled"}, want: true, again: `{"cost_tracking_enabled":false}`,
		},
		{
			path: "/v1/settings/project-trust", file: "trust-surfaces.yaml",
			save: `{"enabled":{"skills":false}}`, hand: map[string]any{"enabled": map[string]any{"skills": false, "project_mcp": false}},
			shown: []string{"enabled", "project_mcp"}, want: false, again: `{"enabled":{"skills":true}}`,
		},
		{
			path: "/v1/settings/web-research", file: "web-research-config.yaml",
			save: `{"search_enabled":false}`, hand: map[string]any{"guess_domains": false},
			shown: []string{"guess_domains"}, want: false, again: `{"search_enabled":true}`,
		},
	}
}

// The settings file is the one source. For every settings file the app saves:
// it holds only what the person set, a hand edit is what the next read shows
// and the next save keeps, a list is replaced only in the version it was read,
// and a file that cannot be read is reported and never saved over.
func TestEverySettingsFileIsTheOneSource(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "config")
	wiring.CleanupBundledRuntime(t, config)
	h := wiring.BuildForTestAt(t, dir)
	server := httptest.NewServer(h.Server)
	t.Cleanup(server.Close)
	provider, _ := SeedTestProvider(t, server.URL, false)

	cases := settingsFileCases(provider)
	requireEverySettingsFile(t, server.URL, cases)
	for _, c := range cases {
		scope := "device"
		if c.project {
			scope = "project"
		}
		t.Run(strings.TrimPrefix(c.path, "/v1/settings/")+" "+scope, func(t *testing.T) {
			file, query := filepath.Join(config, c.file), ""
			if c.project {
				folder := t.TempDir()
				file = settingsoverlay.ProjectOverlayPath(folder, c.file)
				query = "?project_id=" + url.QueryEscape(CreateTestProjectHTTP(t, h.Server, folder).ID)
			}
			(&settingsFileRun{settingsFileCase: c, base: server.URL, url: c.path + query, disk: file}).check(t)
		})
	}
}

// The providers file is a list of entries with an API of its own; the same rule
// holds for each entry's fields.
func TestTheProvidersFileIsTheOneSource(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "config")
	wiring.CleanupBundledRuntime(t, config)
	h := wiring.BuildForTestAt(t, dir)
	server := httptest.NewServer(h.Server)
	t.Cleanup(server.Close)
	id, _ := SeedTestProvider(t, server.URL, false)

	list := &settingsFileRun{base: server.URL, url: "/v1/providers", disk: filepath.Join(config, "providers.local.yaml")}
	entry := &settingsFileRun{base: server.URL, url: "/v1/providers/" + id, disk: list.disk}
	shows := func(when, field string, want any) {
		t.Helper()
		providers, _ := at(list.get(t), []string{"providers"}).([]any)
		for _, provider := range providers {
			if at(provider, []string{"id"}) == id {
				if got := at(provider, []string{field}); !reflect.DeepEqual(got, want) {
					t.Fatalf("%s the provider's %s is %v, want %v", when, field, got, want)
				}
				return
			}
		}
		t.Fatalf("%s the provider is gone: %v", when, providers)
	}
	entry.patch(t, `{"max_concurrent_requests":2}`, "")

	stored := list.stored(t)
	saved, _ := stored["providers"].([]any)
	for _, provider := range saved {
		if fields, _ := provider.(map[string]any); fields["id"] == id {
			fields["label"] = "By hand"
		}
	}
	list.write(t, stored)
	shows("after a hand edit", "label", "By hand")
	entry.patch(t, `{"max_concurrent_requests":3}`, "")
	shows("after the next save", "label", "By hand")
	shows("after the next save", "max_concurrent_requests", 3.0)

	testutil.FailErr(t, "break the file", os.WriteFile(list.disk, []byte("providers: ["), 0o600))
	if status, body := journeyGet(t, list.base, list.url); status < 400 || at(decoded(t, body), []string{"code"}) != string(wire.ApiErrorCodeSettingsFileUnreadable) {
		t.Errorf("an unreadable file is not reported: status=%d body=%s", status, body)
	}
	entry.refuse(t, `{"max_concurrent_requests":4}`, "", wire.ApiErrorCodeSettingsFileUnreadable)
}

// requireEverySettingsFile keeps the cases complete against the API contract.
func requireEverySettingsFile(t *testing.T, base string, cases []settingsFileCase) {
	t.Helper()
	doc, err := openapi.Document()
	testutil.FailErr(t, "read API contract", err)
	covered := func(path string, project bool) bool {
		return slices.ContainsFunc(cases, func(c settingsFileCase) bool { return c.path == path && c.project == project })
	}
	for path, item := range doc.Paths.Map() {
		if !strings.HasPrefix(path, "/v1/settings/") || item.Get == nil || item.Patch == nil {
			continue
		}
		if status, _ := journeyGet(t, base, path); status == http.StatusOK && !covered(path, false) {
			t.Errorf("%s saves a device settings file no case covers", path)
		}
		if item.Patch.Parameters.GetByInAndName("query", "project_id") != nil && !covered(path, true) {
			t.Errorf("%s saves a project settings file no case covers", path)
		}
	}
}

type settingsFileRun struct {
	settingsFileCase
	base, url, disk string
}

func (r *settingsFileRun) check(t *testing.T) {
	set := map[string]bool{}
	before := r.stored(t)
	r.patch(t, r.save, r.version(t))
	for key := range r.stored(t) {
		set[key] = true
	}
	for key := range set {
		if _, had := before[key]; !had && !r.sent(key) {
			t.Errorf("the save stored %s, which the person did not set: %v", key, r.stored(t))
		}
	}

	stale := r.version(t)
	merged := r.stored(t)
	for key, value := range r.hand {
		merged[key] = value
	}
	r.write(t, merged)
	if got := at(r.get(t), r.shown); !reflect.DeepEqual(got, r.want) {
		t.Fatalf("after a hand edit %s shows %v, the file holds %v", strings.Join(r.shown, "."), got, r.want)
	}

	if r.again != "" {
		if r.list != "" {
			r.refuse(t, r.again, stale, wire.ApiErrorCodeSettingsChanged)
		}
		r.patch(t, r.again, r.version(t))
		if got := at(r.get(t), r.shown); !reflect.DeepEqual(got, r.want) {
			t.Fatalf("the next save lost the hand edit of %s: %v", strings.Join(r.shown, "."), got)
		}
		after := r.stored(t)
		for key := range r.hand {
			if _, kept := after[key]; !kept {
				t.Fatalf("the next save dropped %s from the file: %v", key, after)
			}
		}
	}

	testutil.FailErr(t, "break the file", os.WriteFile(r.disk, []byte("rules: ["), 0o600))
	status, body := journeyGet(t, r.base, r.url)
	var answer struct {
		Code     wire.ApiErrorCode                 `json:"code"`
		Rejected []wire.ProjectSettingsRejectedRow `json:"rejected"`
	}
	testutil.FailErr(t, "decode answer", json.Unmarshal(body, &answer))
	if reported := len(answer.Rejected) > 0 || (status >= 400 && answer.Code == wire.ApiErrorCodeSettingsFileUnreadable); !reported {
		t.Errorf("an unreadable file is not reported: status=%d body=%s", status, body)
	}
	r.refuse(t, r.save, "", "")
	if !r.project {
		testutil.FailErr(t, "restore the file", os.Remove(r.disk))
	}
}

// sent reports whether the first save names the setting stored under key.
func (r *settingsFileRun) sent(key string) bool {
	renamed := map[string]string{
		"session_spend_ceiling_usd": "session_spend_ceiling_nano_usd",
	}
	if wireName, ok := renamed[key]; ok {
		key = wireName
	}
	var patch map[string]any
	return json.Unmarshal([]byte(r.save), &patch) == nil && patch[key] != nil
}

func (r *settingsFileRun) get(t *testing.T) any {
	t.Helper()
	status, body := journeyGet(t, r.base, r.url)
	if status != http.StatusOK {
		t.Fatalf("GET %s: status=%d body=%s", r.url, status, body)
	}
	return decoded(t, body)
}

func decoded(t *testing.T, body []byte) any {
	t.Helper()
	var out any
	testutil.FailErr(t, "decode answer", json.Unmarshal(body, &out))
	return out
}

func (r *settingsFileRun) version(t *testing.T) string {
	t.Helper()
	if r.list == "" {
		return ""
	}
	version, _ := at(r.get(t), []string{r.list}).(string)
	return version
}

func (r *settingsFileRun) request(t *testing.T, body, version string) (int, []byte) {
	t.Helper()
	if r.list != "" {
		body = strings.TrimSuffix(body, "}") + fmt.Sprintf(`,%q:%q}`, r.list, version)
	}
	return settingsPatch(t, r.base, r.url, body)
}

func (r *settingsFileRun) patch(t *testing.T, body, version string) {
	t.Helper()
	if status, out := r.request(t, body, version); status != http.StatusOK {
		t.Fatalf("PATCH %s %s: status=%d body=%s", r.url, body, status, out)
	}
}

// refuse requires a save to be refused and to leave the file alone.
func (r *settingsFileRun) refuse(t *testing.T, body, version string, code wire.ApiErrorCode) {
	t.Helper()
	before, err := os.ReadFile(r.disk)
	testutil.FailErr(t, "read settings file", err)
	status, out := r.request(t, body, version)
	var answer struct {
		Code wire.ApiErrorCode `json:"code"`
	}
	testutil.FailErr(t, "decode refusal", json.Unmarshal(out, &answer))
	if status < 400 || (code != "" && answer.Code != code) {
		t.Errorf("a save on other content answered %d %s", status, out)
	}
	if after, err := os.ReadFile(r.disk); err != nil || string(after) != string(before) {
		t.Errorf("a refused save changed the file: %v\n%s", err, after)
	}
}

// stored is the file's settings without its empty ones.
func (r *settingsFileRun) stored(t *testing.T) map[string]any {
	t.Helper()
	out := map[string]any{}
	data, err := os.ReadFile(r.disk)
	if os.IsNotExist(err) {
		return out
	}
	testutil.FailErr(t, "read settings file", err)
	testutil.FailErr(t, "decode settings file", yaml.Unmarshal(data, &out))
	for key, value := range out {
		if unset(value) {
			delete(out, key)
		}
	}
	return out
}

func (r *settingsFileRun) write(t *testing.T, content map[string]any) {
	t.Helper()
	data, err := yaml.Marshal(content)
	testutil.FailErr(t, "encode settings file", err)
	testutil.FailErr(t, "edit the file by hand", os.WriteFile(r.disk, data, 0o600))
}

func unset(value any) bool {
	switch v := value.(type) {
	case nil:
		return true
	case string:
		return v == ""
	case []any:
		return len(v) == 0
	case map[string]any:
		for _, entry := range v {
			if !unset(entry) {
				return false
			}
		}
		return true
	}
	return false
}

func at(value any, path []string) any {
	for _, step := range path {
		switch v := value.(type) {
		case map[string]any:
			value = v[step]
		case []any:
			var index int
			if _, err := fmt.Sscan(step, &index); err != nil || index >= len(v) {
				return nil
			}
			value = v[index]
		default:
			return nil
		}
	}
	return value
}
