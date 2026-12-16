package loopguard

import "testing"

type stubRawRecordObject map[string]any

func (s stubRawRecordObject) RawJSONObject() (map[string]any, int) {
	return s, 64
}

func TestPutCommandOutputRepeatDataRecallJobOutputAndControls(t *testing.T) {
	cases := []struct {
		name       string
		tool       string
		args       map[string]any
		wantHandle string
	}{
		{
			name:       "historical_command_output",
			tool:       "command_output",
			args:       map[string]any{"handle": "job-legacy"},
			wantHandle: "job-legacy",
		},
		{
			name: "recall_job_output_plain_map",
			tool: "recall",
			args: map[string]any{
				"record": map[string]any{
					"view":   "job.output",
					"params": map[string]any{"handle": "job-plain", "cursor": 0},
				},
			},
			wantHandle: "job-plain",
		},
		{
			name: "recall_job_output_raw_sized_wrapper",
			tool: "recall",
			args: map[string]any{
				"record": stubRawRecordObject{
					"view":   "job.output",
					"params": map[string]any{"handle": "job-raw", "cursor": 12},
				},
			},
			wantHandle: "job-raw",
		},
		{
			name:       "unrelated_recall_query",
			tool:       "recall",
			args:       map[string]any{"query": "job-1", "handle": "job-ignored"},
			wantHandle: "",
		},
		{
			name: "unrelated_recall_held_call",
			tool: "recall",
			args: map[string]any{
				"record": map[string]any{
					"view":   "held.call",
					"params": map[string]any{"handle": "held-1"},
				},
			},
			wantHandle: "",
		},
		{
			name: "unrelated_recall_terminal_output",
			tool: "recall",
			args: map[string]any{
				"record": map[string]any{
					"view":   "terminal.output",
					"params": map[string]any{"id": "term-1"},
				},
			},
			wantHandle: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := map[string]any{}
			putCommandOutputRepeatData(data, tc.tool, tc.args)
			got, _ := data["handle"].(string)
			if got != tc.wantHandle {
				t.Fatalf("handle = %q, want %q (data=%+v)", got, tc.wantHandle, data)
			}
		})
	}
}
