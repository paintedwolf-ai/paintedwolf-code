package browser

import (
	"fmt"
	"testing"

	"github.com/go-rod/rod/lib/proto"
)

func TestReportNetworkKeepsFailuresBeforeRecentSuccesses(t *testing.T) {
	var records []NetworkRecord
	for i := range MaxReportedNetwork + 40 {
		r := NetworkRecord{Method: "GET", URL: fmt.Sprintf("/asset/%d", i), Status: 200, AtMS: float64(i)}
		if i == 3 {
			r.Status = 500
		}
		if i == 7 {
			r.Status, r.Failure = 0, "net::ERR_CONNECTION_REFUSED"
		}
		records = append(records, r)
	}
	report, omitted := reportNetwork(records)
	if len(report) != MaxReportedNetwork || omitted != 40 {
		t.Fatalf("reported %d, omitted %d", len(report), omitted)
	}
	if report[0].URL != "/asset/3" || report[1].URL != "/asset/7" {
		t.Fatalf("failures were not kept in request order: first %q, %q", report[0].URL, report[1].URL)
	}
	if last := report[len(report)-1]; last.URL != fmt.Sprintf("/asset/%d", MaxReportedNetwork+39) || last.AtMS != float64(MaxReportedNetwork+39) {
		t.Fatalf("the newest request was dropped: %+v", last)
	}
}

func TestEvidenceAttributesAnsweredRequestsInEitherEventOrder(t *testing.T) {
	route := 2
	for _, servedFirst := range []bool{true, false} {
		ev := newPageEvidence(999_900, nil)
		sent := &proto.NetworkRequestWillBeSent{
			RequestID: "r1", Type: proto.NetworkResourceTypeFetch,
			Request: &proto.NetworkRequest{Method: "GET", URL: "http://127.0.0.1/api"}, Timestamp: 10, WallTime: 1000,
		}
		if servedFirst {
			ev.noteServed("r1", networkServedByRoute, &route)
			ev.requestSent(sent)
		} else {
			ev.requestSent(sent)
			ev.noteServed("r1", networkServedByRoute, &route)
		}
		ev.responseReceived(&proto.NetworkResponseReceived{RequestID: "r1", Response: &proto.NetworkResponse{Status: 201}})
		ev.loadingFinished(&proto.NetworkLoadingFinished{RequestID: "r1", Timestamp: 10.25, EncodedDataLength: 42})
		got := ev.since(evidenceMark{}).Network
		if len(got) != 1 {
			t.Fatalf("served first=%v: records %+v", servedFirst, got)
		}
		r := got[0]
		if r.ServedBy != networkServedByRoute || r.Route == nil || *r.Route != 2 || r.Status != 201 || r.Pending || r.DurationMS != 250 || r.Type != "fetch" || r.AtMS != 100 {
			t.Fatalf("served first=%v: record %+v", servedFirst, r)
		}
	}
}

func TestEvidenceRecordsARedirectAsItsOwnHop(t *testing.T) {
	ev := newPageEvidence(0, nil)
	ev.requestSent(&proto.NetworkRequestWillBeSent{RequestID: "r", Request: &proto.NetworkRequest{Method: "GET", URL: "http://x/old"}, Timestamp: 1, WallTime: 1})
	ev.requestSent(&proto.NetworkRequestWillBeSent{
		RequestID: "r", Request: &proto.NetworkRequest{Method: "GET", URL: "http://x/new"}, Timestamp: 1.1, WallTime: 1.1,
		RedirectResponse: &proto.NetworkResponse{Status: 302},
	})
	ev.loadingFailed(&proto.NetworkLoadingFailed{RequestID: "r", Timestamp: 1.3, ErrorText: "net::ERR_CONNECTION_REFUSED"})
	got := ev.since(evidenceMark{}).Network
	if len(got) != 2 || got[0].Status != 302 || got[0].Pending || got[1].URL != "http://x/new" || got[1].Failure != "net::ERR_CONNECTION_REFUSED" {
		t.Fatalf("redirect records = %+v", got)
	}
}

func TestEvidenceSinceIncludesBufferDroppedNetworkInOmittedCount(t *testing.T) {
	ev := newPageEvidence(0, nil)
	total := maxRetainedNetwork + 25
	for i := range total {
		id := proto.NetworkRequestID(fmt.Sprintf("r-%d", i))
		ev.requestSent(&proto.NetworkRequestWillBeSent{
			RequestID: id,
			Request:   &proto.NetworkRequest{Method: "GET", URL: fmt.Sprintf("http://x/%d", i)},
			Timestamp: proto.MonotonicTime(i),
			WallTime:  proto.TimeSinceEpoch(i),
		})
	}
	got := ev.since(evidenceMark{})
	wantOmitted := total - len(got.Network)
	if got.NetworkOmitted != wantOmitted {
		t.Fatalf("NetworkOmitted = %d, want %d (total=%d reported=%d retained=%d)",
			got.NetworkOmitted, wantOmitted, total, len(got.Network), maxRetainedNetwork)
	}
}

func documentRequest(loader string, wall float64) *proto.NetworkRequestWillBeSent {
	return &proto.NetworkRequestWillBeSent{
		RequestID: proto.NetworkRequestID(loader), LoaderID: proto.NetworkLoaderID(loader),
		Type: proto.NetworkResourceTypeDocument, Request: &proto.NetworkRequest{Method: "GET", URL: "http://x/" + loader},
		WallTime: proto.TimeSinceEpoch(wall),
	}
}

func shownFrame(loader string) *proto.PageFrameNavigated {
	return &proto.PageFrameNavigated{Frame: &proto.PageFrame{LoaderID: proto.NetworkLoaderID(loader)}}
}

func TestEvidenceFollowsTheShownDocument(t *testing.T) {
	ev := newPageEvidence(0, func(line string) (string, error) { return line, nil })
	ev.requestSent(documentRequest("first", 1))
	ev.frameNavigated(shownFrame("first"))
	ev.appendConsole("first")

	// A navigation that becomes a download, and a document inside a frame, leave the page on its document.
	ev.requestSent(documentRequest("download", 2))
	ev.frameNavigated(&proto.PageFrameNavigated{Frame: &proto.PageFrame{ParentID: "main", LoaderID: "inner"}})
	if got := ev.ofShownDocument(); len(got.Log) != 1 || len(got.Network) != 2 || got.Network[1].AtMS != 1000 {
		t.Fatalf("evidence after a download = %+v", got)
	}

	// What the page still does while the next document loads stays its own.
	ev.requestSent(documentRequest("second", 3))
	late := documentRequest("late", 3.5)
	late.LoaderID = "first"
	ev.requestSent(late)
	ev.frameNavigated(shownFrame("second"))
	for range MaxConsoleLogEntries {
		ev.appendConsole("second")
	}
	got := ev.ofShownDocument()
	if len(got.Network) != 1 || got.Network[0].AtMS != 0 || len(got.Log) != MaxConsoleLogEntries {
		t.Fatalf("second document: network %+v, %d lines", got.Network, len(got.Log))
	}
	if got.LogTruncated {
		t.Fatal("a line dropped from the earlier document counts as missing from the shown one")
	}

	// Going back to a document the browser kept shows what it did before.
	ev.frameNavigated(shownFrame("first"))
	got = ev.ofShownDocument()
	if len(got.Network) != 3 || len(got.Log) != 0 || !got.LogTruncated {
		t.Fatalf("first document again = %+v, want its three requests and its dropped line noted", got)
	}
}
