package promptloop

import (
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/tools"
)

func deliveryCoverage(deliveries []tools.SourceDeliveryTag) map[string]string {
	coverage := make(map[string]string, len(deliveries))
	for _, delivery := range deliveries {
		coverage[delivery.Handle] = delivery.Coverage
	}
	return coverage
}

func deliveryHandles(deliveries []tools.SourceDeliveryTag) []string {
	handles := make([]string, 0, len(deliveries))
	for _, delivery := range deliveries {
		handles = append(handles, delivery.Handle)
	}
	return handles
}

// noteDeliveryCoverage adds what each delivery covered to what the turn's
// earlier ones did, and returns it all for a row's tags.
func (st *promptLoopTurnState) noteDeliveryCoverage(deliveries []tools.SourceDeliveryTag) map[string]string {
	if st == nil {
		return deliveryCoverage(deliveries)
	}
	if st.deliveryCoverage == nil {
		st.deliveryCoverage = make(map[string]string, len(deliveries))
	}
	maps.Copy(st.deliveryCoverage, deliveryCoverage(deliveries))
	return st.deliveryCoverage
}

func withTagCoverage(content string, coverage map[string]string) string {
	var tags strings.Builder
	for {
		tag, rest := hostmarker.SplitEvidenceHandleTag(content)
		if tag == "" {
			return tags.String() + content
		}
		handle := hostmarker.EvidenceTagHandle(tag)
		if stated := coverage[handle]; stated != "" {
			tag = "[" + handle + " " + stated + "]\n"
		}
		tags.WriteString(tag)
		content = rest
	}
}
