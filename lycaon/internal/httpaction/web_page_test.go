package httpaction

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolprofiles"

	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/tools"
)

func remoteGET(t *testing.T) requestSpec {
	t.Helper()
	target, err := url.Parse("https://docs.example.test/guide")
	if err != nil {
		t.Fatalf("parse target: %v", err)
	}
	return requestSpec{method: "GET", target: target}
}

func htmlResponse() outboundhttp.Response {
	return outboundhttp.Response{Status: http.StatusOK, Bytes: 612480, ContentType: "text/html; charset=utf-8"}
}

func TestRemotePageClassifiesSuccessfulRemoteHTMLGets(t *testing.T) {
	loopbackTarget, err := url.Parse("http://127.0.0.1:8080/")
	if err != nil {
		t.Fatalf("parse loopback: %v", err)
	}
	cases := []struct {
		name string
		spec func(requestSpec) requestSpec
		resp func(outboundhttp.Response) outboundhttp.Response
		want bool
	}{
		{name: "html", want: true},
		{name: "xhtml", resp: func(r outboundhttp.Response) outboundhttp.Response {
			r.ContentType = "application/xhtml+xml"
			return r
		}, want: true},
		{name: "json", resp: func(r outboundhttp.Response) outboundhttp.Response {
			r.ContentType = "application/json"
			return r
		}},
		{name: "error page", resp: func(r outboundhttp.Response) outboundhttp.Response {
			r.Status = http.StatusNotFound
			return r
		}},
		{name: "post", spec: func(s requestSpec) requestSpec {
			s.method = "POST"
			return s
		}},
		{name: "loopback service", spec: func(s requestSpec) requestSpec {
			s.target = loopbackTarget
			return s
		}},
		{name: "unix socket", spec: func(s requestSpec) requestSpec {
			s.socket = "/tmp/app.sock"
			return s
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, resp := remoteGET(t), htmlResponse()
			if tc.spec != nil {
				spec = tc.spec(spec)
			}
			if tc.resp != nil {
				resp = tc.resp(resp)
			}
			if got := remotePage(spec, resp); got != tc.want {
				t.Fatalf("remotePage = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLoopbackPageIsNotARemotePage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(`<!DOCTYPE html><html><body><h1>Dashboard</h1></body></html>`))
	}))
	t.Cleanup(server.Close)

	ctx, scope := socketref.WithScope(t.Context())
	defer scope.Close()
	ex, err := Perform(ctx, Deps{Boundary: testBoundary()}, map[string]any{
		"url":                server.URL,
		"capability_request": loopbackCapability(t, server.URL),
	}, tools.ToolContext{Identity: tools.InvocationIdentity{Agent: toolprofiles.DefaultToolProfileID}}, ExchangeOptions{})
	testutil.FailErr(t, "perform", err)
	if ex.RemotePage {
		t.Fatal("a page from a local service under test counted as a remote page")
	}
}

func TestPostRedirectGetHTMLRecognizedAsRemotePage(t *testing.T) {
	approveDials(t)
	postURL, err := url.Parse("https://docs.example.test/submit")
	testutil.FailErr(t, "parse post url", err)
	pageURL, err := url.Parse("https://docs.example.test/result")
	testutil.FailErr(t, "parse page url", err)
	loopbackURL, err := url.Parse("http://127.0.0.1:8080/result")
	testutil.FailErr(t, "parse loopback url", err)

	htmlBody := []byte("<!DOCTYPE html><html><body><h1>Result</h1></body></html>")

	cases := []struct {
		name           string
		redirectTo     *url.URL
		wantRemotePage bool
		wantFinalURL   string
	}{
		{
			name:           "remote post redirects 303 to remote html get",
			redirectTo:     pageURL,
			wantRemotePage: true,
			wantFinalURL:   pageURL.String(),
		},
		{
			name:           "direct remote post returning html is not a remote page",
			redirectTo:     nil,
			wantRemotePage: false,
			wantFinalURL:   postURL.String(),
		},
		{
			name:           "remote post redirecting to loopback html is not a remote page",
			redirectTo:     loopbackURL,
			wantRemotePage: false,
			wantFinalURL:   loopbackURL.String(),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prev := doOutboundHTTP
			t.Cleanup(func() { doOutboundHTTP = prev })
			doOutboundHTTP = func(ctx context.Context, req outboundhttp.Request) (outboundhttp.Response, error) {
				if req.BeforeHopRequest != nil {
					if err := req.BeforeHopRequest(ctx, outboundhttp.HopRequest{URL: postURL, Method: http.MethodPost}); err != nil {
						return outboundhttp.Response{}, err
					}
					if tc.redirectTo != nil {
						if err := req.BeforeHopRequest(ctx, outboundhttp.HopRequest{URL: tc.redirectTo, Method: http.MethodGet}); err != nil {
							return outboundhttp.Response{}, err
						}
					}
				}
				resp := outboundhttp.Response{
					Status:      http.StatusOK,
					ContentType: "text/html; charset=utf-8",
					Body:        htmlBody,
					Bytes:       int64(len(htmlBody)),
					FinalURL:    tc.wantFinalURL,
				}
				if tc.redirectTo != nil {
					resp.Redirects = []outboundhttp.Hop{{
						Status:   http.StatusSeeOther,
						URL:      postURL.String(),
						Location: tc.redirectTo.String(),
						Method:   http.MethodGet,
					}}
				}
				return resp, nil
			}

			args := map[string]any{
				"method":    http.MethodPost,
				"url":       postURL.String(),
				"body_text": "submit=1",
			}
			if tc.redirectTo == loopbackURL {
				args["capability_request"] = loopbackCapability(t, "http://127.0.0.1:8080")
			}

			ctx, scope := socketref.WithScope(t.Context())
			defer scope.Close()
			ex, err := Perform(ctx, Deps{Boundary: testBoundary()}, args, tools.ToolContext{
				Identity: tools.InvocationIdentity{Agent: toolprofiles.DefaultToolProfileID},
			}, ExchangeOptions{})
			testutil.FailErr(t, "perform", err)
			if ex.RemotePage != tc.wantRemotePage {
				t.Fatalf("RemotePage = %v, want %v (final=%s)", ex.RemotePage, tc.wantRemotePage, ex.FinalURL)
			}
			if ex.FinalURL != tc.wantFinalURL || len(ex.Response.Body) == 0 {
				t.Fatalf("final=%q body=%d bytes, want %q and non-empty body", ex.FinalURL, len(ex.Response.Body), tc.wantFinalURL)
			}
		})
	}
}
