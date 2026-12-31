package recall_test

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Each filter a recall query accepts has a column that answers it, or a reason
// why a query on records needs none.
func TestEveryRecallFilterIsAnswered(t *testing.T) {
	type place struct {
		relation recordrelations.Name
		column   string
		reason   string
	}
	observation := func(column string) place { return place{relation: recordrelations.Observations, column: column} }
	answers := map[string]place{
		"kind":      {reason: "names the relation to read: a message, a result, a finding and an outcome each have their own"},
		"source":    {reason: "names the relation to read, like kind"},
		"shape":     observation("shape"),
		"path":      observation("path"),
		"session":   observation("session_id"),
		"worker":    {relation: recordrelations.Workers, column: "name"},
		"agent":     observation("agent_type"),
		"project":   observation("scope"),
		"role":      {relation: recordrelations.Messages, column: "role"},
		"handle":    observation("handle_id"),
		"leg":       observation("leg_id"),
		"url":       observation("url"),
		"verified":  observation("verified"),
		"untrusted": observation("untrusted"),
		"check":     observation("handle_id"),
		"trust":     observation("trust"),
		"tool":      observation("tool"),
		"before":    observation("created_at"),
		"after":     observation("created_at"),
		"run":       observation("run_id"),
		"verdict":   {reason: "belongs to the gates of a workflow run, whose recorded outcomes no relation holds"},
		"ref":       observation("message_id"),
	}
	raw, err := config.Read(config.SearchGrammar)
	testutil.FailErr(t, "read the query grammar", err)
	var grammar struct {
		Fields []struct {
			ID string `json:"id"`
		} `json:"fields"`
	}
	testutil.FailErr(t, "decode the query grammar", json.Unmarshal(raw, &grammar))
	if len(grammar.Fields) == 0 {
		t.Fatal("the query grammar has no filter")
	}
	for _, field := range grammar.Fields {
		answer, known := answers[field.ID]
		delete(answers, field.ID)
		if !known {
			t.Errorf("filter %s has no column and no reason", field.ID)
			continue
		}
		if answer.reason != "" {
			continue
		}
		if rel, ok := recordrelations.Lookup(string(answer.relation)); !ok || !slices.Contains(slices.Concat(rel.Columns, rel.Arguments), answer.column) {
			t.Errorf("filter %s is answered by %s.%s, which does not exist", field.ID, answer.relation, answer.column)
		}
	}
	for field := range answers {
		t.Errorf("%s is no filter", field)
	}
}
