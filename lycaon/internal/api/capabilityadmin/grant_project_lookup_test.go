package capabilityadmin

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubGrantProjects struct {
	project.Registry
	get func(ctx context.Context, id string) (*project.Project, error)
}

func (r stubGrantProjects) Get(ctx context.Context, id string) (*project.Project, error) {
	return r.get(ctx, id)
}

func TestCreateApprovalGrantDistinguishesUnknownProjectFromReadFailure(t *testing.T) {
	sockDir, err := os.MkdirTemp("/tmp", "gl-") //nolint:usetesting // Kernel socket paths are length-bounded.
	testutil.FailErr(t, "create socket dir", err)
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "service")
	ln, err := net.Listen("unix", sockPath)
	testutil.FailErr(t, "listen unix socket", err)
	t.Cleanup(func() { _ = ln.Close() })

	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   wire.ApiErrorCode
	}{
		{
			name:       "unknown project",
			err:        project.ErrNotFound,
			wantStatus: http.StatusNotFound,
			wantCode:   wire.ApiErrorCodeProjectNotFound,
		},
		{
			name:       "read failure",
			err:        errors.New("database is locked"),
			wantStatus: http.StatusInternalServerError,
			wantCode:   wire.ApiErrorCodeInternalError,
		},
	}

	categories := []struct {
		name string
		req  wire.CreateApprovalGrantRequest
	}{
		{
			name: "host",
			req: wire.CreateApprovalGrantRequest{
				Category:    wire.ApprovalGrantCategoryHost,
				Scope:       wire.ApprovalGrantScopeProject,
				ProjectID:   "proj-1",
				HostPattern: "example.com",
			},
		},
		{
			name: "socket_path",
			req: wire.CreateApprovalGrantRequest{
				Category:   wire.ApprovalGrantCategorySocketPath,
				Scope:      wire.ApprovalGrantScopeProject,
				ProjectID:  "proj-1",
				SocketPath: sockPath,
			},
		},
	}

	for _, cat := range categories {
		for _, tc := range cases {
			t.Run(cat.name+"/"+tc.name, func(t *testing.T) {
				s, _, _ := elevatedTestHandler(t, func(d *Deps) {
					d.Projects = stubGrantProjects{
						get: func(context.Context, string) (*project.Project, error) {
							return nil, tc.err
						},
					}
				})
				rec := createGrantHTTP(t, s, cat.req)
				var out wire.ErrorResponse
				if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
					t.Fatalf("decode error response: %v (body=%s)", err, rec.Body.String())
				}
				if rec.Code != tc.wantStatus || out.Code != tc.wantCode {
					t.Fatalf("status=%d code=%s, want status=%d code=%s", rec.Code, out.Code, tc.wantStatus, tc.wantCode)
				}
				if grants := s.Grants.Settings.Approvals.GlobalGrants(); len(grants) != 0 {
					t.Fatalf("failed project lookup persisted grants: %+v", grants)
				}
			})
		}
	}
}
