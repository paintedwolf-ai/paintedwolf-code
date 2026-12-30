package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/localdata"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Whoever clears data learns why some of it stayed: a program may still use it,
// or clearing failed.
func TestClearingSaysThatAProgramKeepsFiles(t *testing.T) {
	for name, tc := range map[string]struct {
		failure error
		code    wire.ApiErrorCode
	}{
		"a program is left": {failure: errors.Join(scratch.ErrProgramsLeft), code: wire.ApiErrorCodeLocalDataInUse},
		"clearing failed":   {failure: os.ErrPermission, code: wire.ApiErrorCodeInternalError},
	} {
		t.Run(name, func(t *testing.T) {
			registry, err := localdata.New(t.TempDir())
			testutil.FailErr(t, "open the registry", err)
			registry.SetSessionScratchReclaim(func(context.Context) error { return tc.failure })
			data := &LocalData{localData: registry, responses: &httpio.Responder{Logger: slog.Default()}}
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/v1/local-data/clear", strings.NewReader(`{"buckets":["session_scratch"]}`))
			r.Header.Set("Content-Type", httpio.MediaTypeJSON)
			data.handleClearLocalData(w, r)
			var cleared wire.LocalDataClearResponse
			testutil.FailErr(t, "decode", json.NewDecoder(w.Body).Decode(&cleared))
			if len(cleared.Results) != 1 || cleared.Results[0].OK || cleared.Results[0].Code != tc.code || cleared.Results[0].Message == "" {
				t.Errorf("clearing returned %+v, want code %s", cleared.Results, tc.code)
			}
		})
	}
}
