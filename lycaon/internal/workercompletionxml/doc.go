// Package workercompletionxml holds the parent <task> XML document.
package workercompletionxml

import (
	"encoding/xml"
	"strings"
)

// Doc is the XML document marshaled into parent tool-result content. The
// coordinator reads it, so it names the worker; the job and child session are
// host identity carried by the message's worker summary.
type Doc struct {
	XMLName     xml.Name `xml:"task"`
	Worker      string   `xml:"worker,attr,omitempty"`
	AgentType   string   `xml:"agent_type,attr,omitempty"`
	State       string   `xml:"state,attr"`
	MergeStatus string   `xml:"merge_status,attr,omitempty"`
	HintCode    string   `xml:"hint_code,attr,omitempty"`
	NextRound   int      `xml:"next_round,attr,omitempty"`
	NextRefused string   `xml:"next_refused,attr,omitempty"`
	// PolicyNotice is the host's sentence on a report that one of its checks did not accept, held back or warned about.
	PolicyNotice        Text `xml:"policy_notice,omitempty"`
	Summary             Text `xml:"summary"`
	TaskResult          Text `xml:"task_result,omitempty"`
	ProofJSON           Text `xml:"proof_json,omitempty"`
	ReportJSON          Text `xml:"report_json,omitempty"`
	RejectedJSON        Text `xml:"references_not_accepted_json,omitempty"`
	DecisionRequestJSON Text `xml:"decision_request_json,omitempty"`
}

// Text is element text that the coordinator reads as it was written: quotes,
// links and quoted source carry no XML escapes.
type Text string

// MarshalXML writes text that holds markup characters as CDATA.
func (t Text) MarshalXML(e *xml.Encoder, start xml.StartElement) error {
	text := strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' || r >= 0x20 && r <= 0xFFFD || r >= 0x10000 {
			return r
		}
		return '\uFFFD'
	}, strings.ToValidUTF8(string(t), "\uFFFD"))
	if strings.ContainsAny(text, "&<") || strings.Contains(text, "]]>") {
		return e.EncodeElement(struct {
			Text string `xml:",cdata"`
		}{text}, start)
	}
	return e.EncodeElement(struct {
		Text string `xml:",innerxml"`
	}{text}, start)
}

// Unmarshal parses a <task> completion block. ok is false when content is empty
// or not task XML.
func Unmarshal(content string) (Doc, bool) {
	content = strings.TrimSpace(content)
	if content == "" || !strings.Contains(content, "<task") {
		return Doc{}, false
	}
	var doc Doc
	if err := xml.Unmarshal([]byte(content), &doc); err != nil {
		return Doc{}, false
	}
	return doc, true
}
