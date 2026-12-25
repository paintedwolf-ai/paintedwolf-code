package invariants_test

import (
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/egressclass"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/preflight"
	"github.com/lycaon/lycaon/internal/session/stopping"
	"github.com/lycaon/lycaon/internal/session/turnsettlement"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/invariants/catalogload"
)

const (
	noticeDir    = hostConfig + "user-notices/"
	apiIDs       = "lycaon/pkg/api/api_error_code_ids.generated.go"
	apiHandlers  = "internal/api/handler.go"
	defaultCopy  = "title: Failed\nmessage: Try again\n"
	notification = "notification: {tier: non_catastrophic, scope: app}\n"
	noticeCopy   = defaultCopy + notification
	hiddenCopy   = "user_visible: false"
)

func noticeFiles() map[string]string {
	return map[string]string{
		noticeDir + "defaults.yaml": defaultCopy,
		apiIDs:                      "package api\nconst Failed = \"failed\"\nfunc AllApiErrorCodeValues() {}\n",
		"lycaon/pkg/api/notice_codes.generated.go": "package api\nconst Notice = \"failed\"\n",
		"lycaon/internal/worker/failure.go":        "package worker\nfunc ExecuteFailureCode() string { return \"failed\" }\n",
		"lycaon/" + apiHandlers:                    "package api\nfunc promptHostErrorCode() string { return \"failed\" }\nfunc handle(){ Fail(0, \"failed\") }\n",
	}
}

func TestNoticeInputs(t *testing.T) {
	surface := func(name, channel string) inputPair {
		return catalogPair("user-notice-"+name+"-closure", noticeDir+"failed.yaml", 1, "raised:failed", hiddenCopy, noticeCopy+"surfaces: ["+channel+"]", noticeFiles())
	}
	egress := noticeFiles()
	egress["lycaon/internal/egressclass/egress.go"] = "package egressclass\nfunc All() {}\n"
	for _, c := range egressclass.All() {
		if c.NoticeCode != "" {
			egress[noticeDir+c.NoticeCode+".yaml"] = noticeCopy + "surfaces: [http]"
		}
	}
	stops := noticeFiles()
	stops["lycaon/internal/session/turnsettlement/notices.go"] = "package turnsettlement\nfunc NoticeCodes() {}\n"
	codes := turnsettlement.NoticeCodes()
	for _, code := range codes {
		stops[noticeDir+code+".yaml"] = noticeCopy + "surfaces: [closeout_blocked]"
	}
	transcript := noticeFiles()
	transcript["lycaon/internal/session/stopping/prompts.go"] = "package stopping\nconst PromptNotRestoredCode = \"PROMPT_NOT_RESTORED\"\n"
	transcript[noticeDir+stopping.PromptNotRestoredCode+".yaml"] = noticeCopy + "surfaces: [transcript]"
	probes := noticeFiles()
	probes["lycaon/internal/preflight/probe.go"] = "package preflight\n"
	for _, code := range []string{preflight.CodeOSBelowFloor, preflight.CodeConfigDirUnwritable, preflight.CodeHostFileLimitReached,
		preflight.CodeDiskSpaceLow, preflight.CodeCommandPathLimited, policycode.GitEngineUnavailable.String(),
		preflight.CodeScannerEngineUnavailable, policycode.BrowserEngineUnavailable.String(), preflight.CodeDecisionEngineUnavailable,
		preflight.CodeOCREngineUnavailable, preflight.CodeNoProviderConfigured, preflight.CodeLiteUnavailable} {
		probes[noticeDir+code+".yaml"] = noticeCopy + "surfaces: [preflight]"
	}
	checkInputs(t, catalogload.Family, []inputPair{
		surface("host-error", "host_error"),
		surface("worker-failure", "worker_failure"),
		surface("http", "http"),
		catalogPair("user-notice-closeout-blocked-closure", noticeDir+codes[0]+".yaml", 1, "raised:"+codes[0], hiddenCopy, noticeCopy+"surfaces: [closeout_blocked]", stops),
		catalogPair("user-notice-transcript-closure", noticeDir+stopping.PromptNotRestoredCode+".yaml", 1, "raised:"+stopping.PromptNotRestoredCode, hiddenCopy, noticeCopy+"surfaces: [transcript]", transcript),
		catalogPair("preflight-probe-codes-have-actionable-notices", noticeDir+"OS_BELOW_FLOOR.yaml", 1, "OS_BELOW_FLOOR", hiddenCopy, noticeCopy+"surfaces: [preflight]", probes),
		catalogPair("preflight-notices-are-raised-and-app-scoped", noticeDir+"unused.yaml", 1, "unused", noticeCopy+"surfaces: [preflight]", noticeCopy+"surfaces: [http]", noticeFiles()),
		catalogPair("egress-failure-codes-have-notices", noticeDir+"provider_unreachable.yaml", 1, "provider_unreachable", hiddenCopy, noticeCopy+"surfaces: [http]", egress),
	})
}

func TestLedgerInputs(t *testing.T) {
	files := noticeFiles()
	ledger := noticeFiles()
	var handlers strings.Builder
	handlers.WriteString("package api\nfunc handle() {\n")
	for _, value := range api.AllApiErrorCodeValues() {
		code := string(value)
		ledger[noticeDir+code+".yaml"] = hiddenCopy
		handlers.WriteString("Fail(0, " + strconv.Quote(code) + ")\n")
	}
	files["lycaon/internal/worker/failure.go"] = "package worker\nfunc ExecuteFailureCode() string { return \"\" }\n"
	pair := catalogPair("api-error-codes-close-over-the-ledger", apiHandlers, 3, "not_declared", strings.Replace(handlers.String(), "{\n", "{\nFail(0, \"not_declared\")\n", 1)+"}", handlers.String()+"}", files)
	pair.input = "lycaon/" + apiHandlers
	checkInputs(t, catalogload.Family, []inputPair{
		pair,
		catalogPair("user-notice-ledger-is-documented", noticeDir+"not_declared.yaml", 1, "not_declared", hiddenCopy, "", ledger),
	})
}
