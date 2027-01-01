package browser

import (
	"strings"
	"time"

	"github.com/go-rod/rod"
)

const (
	// driveSettleTime is what the steps of one drive may together wait for the page to become
	// idle. It is a part of the drive's time: a page can stream or animate without end.
	driveSettleTime = 10 * time.Second
	// minSettleTime lets a quiet page show that it is idle after that time is used up.
	minSettleTime = 800 * time.Millisecond
	// observeGrace is for a new document to load and for reading it, beside the wait for idle.
	observeGrace = documentLoadTime + 3*time.Second
	// callReserve is what a step's deadline leaves of the call to report the step.
	callReserve = 2 * time.Second
	// documentLoadTime is the age from which a document is read although it is still loading.
	documentLoadTime = 5 * time.Second
	minStepTimeoutMS = 500
)

// settleBudget is what a drive has left for waiting on idle.
type settleBudget struct{ left time.Duration }

func newSettleBudget() *settleBudget { return &settleBudget{left: driveSettleTime} }

func (b *settleBudget) next() time.Duration { return max(b.left, minSettleTime) }

func (b *settleBudget) spendSince(started time.Time) { b.left -= time.Since(started) }

func (a CaptureAction) settles() bool {
	return strings.TrimSpace(a.Wait) == DefaultWaitIdle
}

// withinCall shortens a step's deadline to end before its call does, so the step reports
// what it waited for. Zero stays zero.
func withinCall(page *rod.Page, timeoutMS int) int {
	deadline, bounded := page.GetContext().Deadline()
	if !bounded || timeoutMS == 0 {
		return timeoutMS
	}
	left := int((time.Until(deadline) - callReserve).Milliseconds())
	return max(min(timeoutMS, left), minStepTimeoutMS)
}

// awaitDocument waits until the shown document has loaded, or has a body and has been
// loading for documentLoadTime: a response that never ends never finishes loading.
func awaitDocument(page *rod.Page) error {
	_, err := page.Eval(`(loadMS) => new Promise((resolve) => {
  const look = () => {
    if (document.readyState === "complete" || (document.body && performance.now() >= loadMS)) resolve();
    else setTimeout(look, 50);
  };
  look();
})`, documentLoadTime.Milliseconds())
	return err
}
