package db

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestReleasedJournalsAcquireOnlyMissingDiscriminators(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "store.db")
	source := releasedRevision4Store(t, path)
	inputs := map[string]turnkind.Kind{
		`{"text":"","recovery":null}`:                           turnkind.User,
		`{"text":"retry","recovery":{"action":"retry"}}`:        turnkind.Recovery,
		`{"host_signal":{"kind":"host_loop_wake","id":"wake"}}`: turnkind.HostSignal,
		`{"recovery":{},"host_signal":{}}`:                      "",
		`{"turn_kind":"unknown","text":"preserve"}`:             "",
		`"pw-recovery-v1:opaque"`:                               "",
		"":                                                      "",
	}
	inputID := func(seq int) string { return fmt.Sprintf("journal-%d", seq) }
	var journals []string
	for input := range inputs {
		journals = append(journals, input)
		seq := len(journals)
		_, err := source.ExecContext(ctx, `INSERT INTO prompt_submissions
			(id,session_id,admission_seq,project_id,input_digest,input_json,status,created_at,origin,submitted_by)
			VALUES(?,'fixture-session',?,'fixture-project','digest',?,'complete',strftime('%Y-%m-%dT%H:%M:%SZ','now'),'user',(SELECT id FROM people WHERE role='owner'))`, inputID(seq), seq, input)
		testutil.FailErr(t, "seed prompt", err)
		_, err = source.ExecContext(ctx, `INSERT INTO turns
			(id,session_id,project_id,origin,input_json,status,created_at,updated_at,progressed_at)
			VALUES(?,'fixture-session','fixture-project','user',?,'complete',strftime('%Y-%m-%dT%H:%M:%SZ','now'),strftime('%Y-%m-%dT%H:%M:%SZ','now'),strftime('%Y-%m-%dT%H:%M:%SZ','now'))`, inputID(seq), input)
		testutil.FailErr(t, "seed turn", err)
	}
	asks := map[string]string{}
	for _, form := range api.AllFeedbackResponseTypeValues() {
		for _, state := range []string{"answered", "pending"} {
			id := state + "-" + string(form)
			raw := fmt.Sprintf(`{"coordinator_ask":{"state":%q,"response_type":%q}}`, state, form)
			if state == "answered" {
				asks[id] = string(form)
			} else {
				asks[id] = ""
			}
			_, err := source.ExecContext(ctx, `INSERT INTO workflow_runs
				(id,session_id,project_id,workflow_id,workflow_version,status,current_phase,vars_json,created_at,updated_at,completed_at)
				VALUES(?,'fixture-session','fixture-project','workflow','1','complete','phase',?,strftime('%Y-%m-%dT%H:%M:%SZ','now'),strftime('%Y-%m-%dT%H:%M:%SZ','now'),strftime('%Y-%m-%dT%H:%M:%SZ','now'))`, id, raw)
			testutil.FailErr(t, "seed workflow", err)
		}
	}
	testutil.FailErr(t, "close released source", source.Close())
	testutil.FailErr(t, "upgrade journals", UpgradeStaged(ctx, path))
	upgraded, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open upgraded journals", err)
	defer func() { testutil.FailErr(t, "close upgraded journals", upgraded.Close()) }()
	for id, want := range asks {
		var answer string
		testutil.FailErr(t, "read answer", upgraded.QueryRowContext(ctx, `SELECT COALESCE(json_extract(vars_json,'$.coordinator_ask.answer_type'),'') FROM workflow_runs WHERE id=?`, id).Scan(&answer))
		if answer != want {
			t.Errorf("%s: form %q, want %q", id, answer, want)
		}
	}
	for i, input := range journals {
		var prompt, turn string
		testutil.FailErr(t, "read both journals", upgraded.QueryRowContext(ctx, `SELECT p.input_json,t.input_json FROM prompt_submissions p JOIN turns t ON t.id=p.id WHERE p.id=?`, inputID(i+1)).Scan(&prompt, &turn))
		if turn != prompt {
			t.Fatalf("journal owners disagree for %s", input)
		}
		kind := inputs[input]
		if kind == "" {
			if input != turn {
				t.Fatalf("unclassifiable or protected input changed from %q to %q", input, turn)
			}
			continue
		}
		var before, after map[string]any
		testutil.FailErr(t, "decode original", json.Unmarshal([]byte(input), &before))
		testutil.FailErr(t, "decode upgraded", json.Unmarshal([]byte(turn), &after))
		before["turn_kind"] = string(kind)
		if !reflect.DeepEqual(before, after) {
			t.Errorf("upgrade produced %v, want %v", after, before)
		}
	}
}

// Only the new discriminator may differ from a released journal.
func expectedJournalInput(t *testing.T, input string) string {
	t.Helper()
	if input == "" {
		return input
	}
	var payload any
	testutil.FailErr(t, "decode released journal", json.Unmarshal([]byte(input), &payload))
	fields, object := payload.(map[string]any)
	if _, present := fields["turn_kind"]; !object || present {
		return input
	}
	for _, fact := range turnkind.Facts() {
		if fact.Recovery != (fields["recovery"] != nil) || fact.HostSignal != (fields["host_signal"] != nil) {
			continue
		}
		var compact bytes.Buffer
		testutil.FailErr(t, "compact released journal", json.Compact(&compact, []byte(input)))
		head := strings.TrimSuffix(compact.String(), "}")
		if len(fields) > 0 {
			head += ","
		}
		return head + fmt.Sprintf(`"turn_kind":%q}`, fact.Kind)
	}
	return input
}
