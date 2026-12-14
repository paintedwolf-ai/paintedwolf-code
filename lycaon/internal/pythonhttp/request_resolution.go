package pythonhttp

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func (a *GuestHTTPAdapter) performPrepared(ctx context.Context, req GuestHTTPRequest, opts httpaction.ExchangeOptions) (httpaction.Exchange, error) {
	entry := a.authority.entryTool()
	prepared, err := prepareGuestRequest(entry, req)
	if err != nil {
		return httpaction.Exchange{}, err
	}
	tc := a.authority.Tool
	tc.Invocation.Contract.SecretReferenceSurface = toolcontract.SecretSurfaceHTTPRequest
	tc.Effects.CanonicalArgs = prepared.args
	tc.Effects.Secrets = nil
	args := prepared.args
	if secretcap.ReferenceUseInSlots(args, requestSlots).Complete {
		resolve := a.authority.Deps.ResolveSecrets
		if resolve == nil {
			return httpaction.Exchange{}, &toolrejection.ToolReject{Code: toolrejection.SecretReferenceUnavailableCode}
		}
		res, err := resolve(ctx, args, secretcap.ResolveContext{
			ProjectID: tc.Identity.ProjectID, ChatSessionID: tc.ChatSessionID(), SessionID: tc.Identity.SessionID,
			ToolCallID: tc.Identity.ToolCallID, ToolName: entry, Slots: requestSlots,
		})
		if err != nil {
			if reject, ok := toolrejection.SecretCapabilityReject(err); ok {
				return httpaction.Exchange{}, reject
			}
			return httpaction.Exchange{}, &toolrejection.ToolReject{Code: toolrejection.SecretReferenceFailedCode}
		}
		defer res.Finish(context.WithoutCancel(ctx))
		tc.Effects.Secrets = res
		args = res.Arguments
		ctx = secretcap.WithResolution(ctx, res)
		if review := opts.ReviewLoopback; review != nil {
			opts.ReviewLoopback = func(ctx context.Context, tc tools.ToolContext, _ map[string]any, port uint16) (tools.ToolContext, error) {
				return review(ctx, tc, prepared.args, port)
			}
		}
	}
	opts.EchoScreen = a.authority.EchoScreen
	opts.PreparedBody = prepared.body
	opts.PreparedForm = prepared.form
	return httpaction.Perform(ctx, a.authority.Deps, args, tc, opts)
}

func (a *GuestHTTPAdapter) referenceURL(raw string) string {
	return secretcap.ReferenceURL(raw, a.authority.EchoScreen.ReferenceEchoes)
}

func (a *GuestHTTPAdapter) responseHead(id string, head outboundhttp.ResponseHead) GuestHTTPResponse {
	result := GuestHTTPResponse{StreamHandleID: id, StatusCode: head.Status, FinalURL: a.referenceURL(head.FinalURL), Headers: map[string]string{}, Redirects: a.redirectHistory(head.Redirects)}
	values := map[string][]string{}
	for _, h := range head.Headers {
		value := a.authority.EchoScreen.ReferenceEchoes(h.Value)
		if strings.EqualFold(h.Name, "Location") {
			value = a.referenceURL(h.Value)
		}
		name := a.authority.EchoScreen.ReferenceEchoes(h.Name)
		values[name] = append(values[name], value)
	}
	for name, group := range values {
		result.Headers[name] = strings.Join(group, ", ")
	}
	return result
}
