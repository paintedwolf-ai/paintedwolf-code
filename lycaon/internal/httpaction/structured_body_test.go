package httpaction

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// V4 observed empty bodies for body_json and body_form before the owner
// implemented those sources. Exercise the public exchange entry for all four.
func TestPerformSerializesStructuredBodiesAndPreservesPreparedBytes(t *testing.T) {
	for _, tc := range []struct {
		name              string
		args              map[string]any
		prepared          []byte
		wire, contentType string
	}{
		{"json", map[string]any{"body_json": map[string]any{"t": "<>&", "b": json.Number("1.10"), "a": json.Number("12345678901234567890")}}, nil, `{"a":12345678901234567890,"b":1.10,"t":"<>&"}`, "application/json"},
		{"form", map[string]any{"body_form": []any{map[string]any{"name": "b", "value": " &é"}, map[string]any{"name": "a", "value": ""}, map[string]any{"name": "b", "value": "3"}}}, nil, "b=+%26%C3%A9&a=&b=3", "application/x-www-form-urlencoded"},
		{"text", map[string]any{"body_text": "unchanged"}, nil, "unchanged", ""},
		{"opaque", map[string]any{}, []byte{0, 255}, "\x00\xff", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != tc.wire || r.Header.Get("Content-Type") != tc.contentType {
					t.Error("wire body or content type differed")
				}
			}))
			defer server.Close()
			args := tc.args
			args["method"], args["url"], args["capability_request"] = "POST", server.URL, loopbackCapability(t, server.URL)
			_, err := Perform(t.Context(), Deps{Boundary: testBoundary()}, args, sessionContext(t.TempDir(), tc.name), ExchangeOptions{PreparedBody: tc.prepared})
			testutil.FailErr(t, "send prepared body", err)
			if tc.prepared == nil {
				_, err = Perform(t.Context(), Deps{}, args, sessionContext(t.TempDir(), "conflict"), ExchangeOptions{PreparedBody: []byte{}})
				if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.ToolArgsInvalid {
					t.Fatal("combined prepared and structured body was not refused")
				}
			}
		})
	}
}
