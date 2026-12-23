package webresearch

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/visualscreen"
	"github.com/lycaon/lycaon/internal/webindex"
	"github.com/lycaon/lycaon/pkg/api"
)

func registerFetchTool(reg *tools.DefaultRegistry, deps ToolDeps) error {
	return reg.Register("fetch_url", func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		rawURL, _ := args["url"].(string)
		offset := intArg(args, "offset")
		limit := intArg(args, "limit")
		saveAs, hasSaveAs, saveErr := tools.SaveAsArg(args)
		if saveErr != nil {
			return "", saveErr
		}
		if hasSaveAs {
			effect, replayed, err := tools.PreflightSaveAs(ctx, tctx, FetchURLToolName, saveAs)
			if err != nil {
				return "", err
			}
			if replayed != nil {
				return tools.FormatReplayedSaveAs(replayed)
			}
			saveAs = effect.RelPath
		}
		// Each remote host requires its own egress decision.
		contest, _ := args["unredact"].(string)
		dial := toolEgress{image: "fetch_url", origin: deps.addressOrigin(ctx, tctx, rawURL)}
		ctx = withToolEgressGate(ctx, deps, tctx, dial, contest, screenDestination{})
		defer confine.ForgetEgressAction(tctx.Identity.SessionID, tctx.Identity.ToolCallID)
		out, fetched, err := fetchURLTool(ctx, fetchURLToolArgs{
			Crawler:      deps.Crawler,
			URL:          rawURL,
			Offset:       offset,
			Limit:        limit,
			SaveAs:       saveAs,
			Index:        deps.Index,
			Budget:       deps.FetchBudget,
			VisualScreen: deps.VisualScreen,
			Tctx:         tctx,
		})
		if err != nil {
			return "", mapFetchToolErr(err)
		}
		if err := refusedRequest(ctx); err != nil {
			return "", err
		}
		if deps.FetchWarmHook != nil && fetched != nil {
			deps.FetchWarmHook(ctx, tctx.Identity.SessionID, tctx.Identity.ToolCallID, fetched.URL, fetched.Title, projectDirFrom(tctx))
		}
		return appendSecretReceipt(ctx, out), nil
	})
}

// refusedRequest returns the refusal the outbound gate or secret screening
// recorded for this call, if any.
func refusedRequest(ctx context.Context) error {
	if host, denied := egressgate.Denied(ctx); denied {
		return hostDeniedReject(host)
	}
	if fault, ok := SecretScreenFaulted(ctx); ok {
		return secretScreenFaultReject(fault)
	}
	if denied, ok := SecretScreenDenied(ctx); ok {
		return secretScreenRejectFromErr(denied)
	}
	return nil
}

// addressOrigin reports how the calling session or its chat came by exactly
// this address, taking the stronger of the two.
func (d ToolDeps) addressOrigin(ctx context.Context, tctx tools.ToolContext, rawURL string) confine.AddressOrigin {
	rawURL = strings.TrimSpace(rawURL)
	if d.AddressOrigin == nil || rawURL == "" {
		return confine.AddressAuthored
	}
	session, chat := tctx.Identity.SessionID, tctx.ChatSessionID()
	origin := d.AddressOrigin(ctx, session, rawURL)
	if chat != session {
		origin = min(origin, d.AddressOrigin(ctx, chat, rawURL))
	}
	return origin
}

type fetchURLToolArgs struct {
	Crawler      *Crawler
	URL          string
	Offset       int
	Limit        int
	SaveAs       string
	Index        *webindex.Store
	Budget       *FetchBudget
	VisualScreen *visualscreen.Gate
	Tctx         tools.ToolContext
}

// fetchURLTool returns a cached line range or a fetched structural view.
func fetchURLTool(ctx context.Context, a fetchURLToolArgs) (string, *FetchURLResult, error) {
	if a.Offset < 0 || a.Limit < 0 {
		return "", nil, &toolrejection.ToolReject{
			Code: policycode.ToolArgsInvalid,
			Data: map[string]any{"reason": "offset and limit must be at least 1"},
		}
	}
	// A limit without an offset starts at the first line.
	if a.Limit > 0 && a.Offset == 0 {
		a.Offset = 1
	}
	if a.Offset > 0 && a.Limit == 0 {
		return "", nil, &toolrejection.ToolReject{
			Code: policycode.ToolArgsInvalid,
			Data: map[string]any{"reason": "offset needs a limit — an open-ended range is the head-and-map default"},
		}
	}

	rawURL := CanonicalFetchURL(a.URL)
	u, err := normalizeFetchURL(rawURL)
	if err != nil {
		return "", nil, err
	}
	// Secret screening uses the invocation context before cache access or fetching.
	screenedURL, err := screenOutbound(ctx, secretmatch.SurfaceFetchURL, httpDestination(u), u.String())
	if err != nil {
		return "", nil, err
	}
	if screenedURL != u.String() {
		u, err = normalizeFetchURL(screenedURL)
		if err != nil {
			return "", nil, err
		}
		rawURL = u.String()
	}
	return fetchURLTextTool(ctx, a, rawURL)
}

func fetchURLTextTool(ctx context.Context, a fetchURLToolArgs, rawURL string) (string, *FetchURLResult, error) {
	entry, hit := tooloutput.ReadFetchCache(rawURL)
	var res FetchURLResult
	var fetched *FetchURLResult
	ext := entry.Ext
	if hit {
		res = fetchResultFromCache(entry)
		if class, reason := classifyFetchMIME(res.ContentType, rawURLPath(res.URL), []byte(res.Text)); class != mimeTextual {
			return "", nil, &toolrejection.ToolReject{Code: policycode.FetchUrlTypeUnsupported, Data: map[string]any{"content_type": mediaTypeOnly(res.ContentType), "reason": reason}}
		}
	} else {
		release, err := acquireFetchBudget(ctx, a, rawURL)
		if err != nil {
			return "", nil, err
		}
		body, err := a.Crawler.fetchBytes(ctx, FetchOptions{URL: rawURL})
		release()
		if err != nil {
			return "", nil, err
		}
		if isImageMIME(body.ContentType) || isImageExtension(rawURLPath(body.URL)) {
			return handleFetchVisual(ctx, a, body)
		}
		if class, reason := classifyFetchMIME(body.ContentType, rawURLPath(body.URL), body.Body); class != mimeTextual {
			return "", nil, &toolrejection.ToolReject{Code: policycode.FetchUrlTypeUnsupported, Data: map[string]any{"content_type": mediaTypeOnly(body.ContentType), "reason": reason}}
		}
		res = fetchTextResult(body)
		fetched = &res
		ext = fetchCacheExt(res)
		// Redirecting URLs retain the caller's cache key.
		_ = tooloutput.WriteFetchCache(rawURL, fetchResultCacheEntry(res, ext))
		ingestFetchedPage(ctx, a.Index, res)
	}
	stateFetchStatus(a.Tctx, res.Status)
	noteRetrievedFrom(a.Tctx, res.URL)
	if a.SaveAs != "" {
		var fallback string
		if a.Offset > 0 && a.Limit > 0 {
			fallback = FormatFetchRange(res.URL, res.Text, a.Offset, a.Limit)
		} else {
			var outline fileoutline.Result
			if len(res.Text) > inlineFullMaxBytes {
				outline = fileoutline.AnalyzeText(ctx, "page."+ext, []byte(res.Text))
			}
			fallback = FormatFetchResult(res, outline, hit)
		}
		exported, expErr := exportFetchURLResult(ctx, a.Tctx, a.SaveAs, res, a.Offset, a.Limit, hit, fallback)
		return exported, fetched, expErr
	}
	if a.Offset > 0 && a.Limit > 0 {
		return FormatFetchRange(res.URL, res.Text, a.Offset, a.Limit), fetched, nil
	}
	var outline fileoutline.Result
	if len(res.Text) > inlineFullMaxBytes {
		outline = fileoutline.AnalyzeText(ctx, "page."+ext, []byte(res.Text))
	}
	return FormatFetchResult(res, outline, hit), fetched, nil
}

func isImageMIME(contentType string) bool {
	ct := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	return strings.HasPrefix(ct, "image/") || ct == "image/svg+xml"
}

func isImageExtension(urlPath string) bool {
	ext := strings.ToLower(path.Ext(strings.TrimSpace(urlPath)))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".ico":
		return true
	default:
		return false
	}
}

func mapFetchToolErr(err error) error {
	if err == nil {
		return nil
	}
	toolReject := &toolrejection.ToolReject{}
	if errors.As(err, &toolReject) {
		return err
	}
	var denied *egressgate.HostDeniedError
	if errors.As(err, &denied) {
		return hostDeniedReject(denied.Host)
	}
	var secretFault *SecretScreenFaultError
	if errors.As(err, &secretFault) {
		return secretScreenFaultReject(secretFault)
	}
	var secretDenied *SecretDeniedError
	if errors.As(err, &secretDenied) {
		return secretScreenRejectFromErr(secretDenied)
	}
	var tooLarge FetchBodyTooLargeError
	if errors.As(err, &tooLarge) {
		return &toolrejection.ToolReject{
			Code: policycode.FetchUrlBodyTooLarge,
			Data: map[string]any{
				"bytes":          tooLarge.Actual,
				"max_bytes":      tooLarge.Limit,
				"resource_limit": true,
			},
		}
	}
	var invalidURL *InvalidURLError
	if errors.As(err, &invalidURL) {
		return &toolrejection.ToolReject{
			Code: policycode.FetchUrlInvalidUrl,
			Data: map[string]any{"detail": invalidURL.Error()},
		}
	}
	var destinationDenied *egress.DestinationDeniedError
	if errors.As(err, &destinationDenied) {
		return &toolrejection.ToolReject{
			Code: policycode.FetchUrlBlocked,
			Data: map[string]any{"detail": destinationDenied.Error()},
		}
	}
	return err
}

func acquireFetchBudget(ctx context.Context, a fetchURLToolArgs, rawURL string) (func(), error) {
	b := a.Budget
	if b == nil {
		return nil, fmt.Errorf("fetch budget required")
	}
	return b.Acquire(ctx, a.Tctx.Identity.SessionID, rawURL)
}

// noteRetrievedFrom records source attribution for live and cached results.
func noteRetrievedFrom(tctx tools.ToolContext, observedURL string) {
	if tctx.Effects.Out == nil {
		return
	}
	if host := fetchProvenanceHost(observedURL); host != "" && host != "unknown" {
		tctx.Effects.Out.RetrievedFrom = host
	}
}

func rawURLPath(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Path
}

// stateFetchStatus puts the page's HTTP status on the call's action card.
func stateFetchStatus(tctx tools.ToolContext, status int) {
	if status > 0 {
		tctx.Effects.Out.StateCardFact(api.ActionFact{Kind: api.ActionFactResult, Outcome: api.ActionResultOutcomeCompleted, HTTPStatus: &status})
	}
}
