package mcp

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/httpclient"
)

// IsAdminCode reports whether err carries the admin code, for tests in this directory.
func IsAdminCode(err error, code string) bool {
	var ae *AdminError
	return errors.As(err, &ae) && ae.Code == code
}

func TestAdminErrorCodeRoundTrip(t *testing.T) {
	err := AdminErrID(RejectRemoteRequiresHTTPS, "coropa")
	if !IsAdminCode(err, RejectRemoteRequiresHTTPS) {
		t.Fatalf("IsAdminCode = false for %+v", err)
	}
	if !errors.Is(err, err) {
		t.Fatal("errors.Is self")
	}
	if got := err.Error(); got != RejectRemoteRequiresHTTPS+": coropa" {
		t.Fatalf("Error() = %q", got)
	}
}

func TestAdminWrapUnwrapsCause(t *testing.T) {
	err := AdminWrap(CodePersistFailed, io.ErrClosedPipe)
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Unwrap lost cause: %v", err)
	}
	if !IsAdminCode(err, CodePersistFailed) {
		t.Fatalf("code = %v", err)
	}
}

func TestSyncFailureNamesItsCause(t *testing.T) {
	redirected := fmt.Errorf("initialize: %w", &httpclient.RedirectRefusedError{Status: http.StatusFound, Address: "https://moved.example"})
	cases := []struct {
		err           error
		code, address string
	}{
		{errors.New("register_tool: duplicate"), CodeSyncFailed, ""},
		{fmt.Errorf("local mcp: %w", confine.ErrNotConfined), CodeConfinementUnavailable, ""},
		{redirected, CodeEndpointRedirected, "https://moved.example"},
	}
	for _, tc := range cases {
		if got := SyncFailure(tc.err); got.Code != tc.code || got.Address != tc.address {
			t.Errorf("SyncFailure(%v) = %q at %q, want %q at %q", tc.err, got.Code, got.Address, tc.code, tc.address)
		}
	}
	var signIn *AdminError
	if !errors.As(oauthErr(redirected), &signIn) || signIn.Code != CodeEndpointRedirected || signIn.Address == "" {
		t.Errorf("sign-in failure = %+v, want the redirect and its address", signIn)
	}
}

func TestPersistErrPreservesDuplicateID(t *testing.T) {
	err := persistErr(&DuplicateIDError{Layer: CatalogLayerUser, ID: "dup"})
	if !IsAdminCode(err, RejectDuplicateID) {
		t.Fatalf("code = %v", err)
	}
}

func TestOAuthErrCodesFailure(t *testing.T) {
	err := oauthErr(errors.New("protected resource metadata has no authorization servers"))
	if !IsAdminCode(err, CodeOAuthFailed) {
		t.Fatalf("code = %v", err)
	}
}

func TestOAuthErrMapsRegistrationRequired(t *testing.T) {
	err := oauthErr(ErrOAuthRegistrationRequired)
	if !IsAdminCode(err, CodeOAuthRegistrationRequired) {
		t.Fatalf("code = %v", err)
	}
}
