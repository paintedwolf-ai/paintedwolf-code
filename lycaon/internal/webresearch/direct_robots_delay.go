package webresearch

import (
	"strconv"
	"strings"
	"time"

	"github.com/jimsmart/grobotstxt"
)

// robotsCrawlDelay returns the Crawl-delay that robots.txt asks of this
// crawler: that of the groups naming it, or else of the groups for everyone.
func robotsCrawlDelay(body string) time.Duration {
	product, _, _ := strings.Cut(directSearchUserAgent, "/")
	reader := &crawlDelayReader{RobotsMatcher: grobotstxt.NewRobotsMatcher(), product: product}
	grobotstxt.Parse(body, reader)
	if reader.named {
		return reader.forUs
	}
	return reader.forAll
}

// crawlDelayReader follows the groups of a robots.txt.
type crawlDelayReader struct {
	*grobotstxt.RobotsMatcher
	product string
	// inRules marks that the group's agent lines are over.
	inRules       bool
	us, all       bool
	named         bool
	forUs, forAll time.Duration
}

func (r *crawlDelayReader) HandleUserAgent(_ int, agent string) {
	if r.inRules {
		r.inRules, r.us, r.all = false, false, false
	}
	agent, _, _ = strings.Cut(strings.TrimSpace(agent), "/")
	switch {
	case strings.EqualFold(agent, r.product):
		r.us, r.named = true, true
	case agent == "*" || strings.HasPrefix(agent, "* "):
		r.all = true
	}
}

func (r *crawlDelayReader) HandleAllow(int, string)    { r.inRules = true }
func (r *crawlDelayReader) HandleDisallow(int, string) { r.inRules = true }

func (r *crawlDelayReader) HandleUnknownAction(_ int, action, value string) {
	if !strings.EqualFold(action, "crawl-delay") {
		return
	}
	r.inRules = true
	secs, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
	if err != nil || secs <= 0 {
		return
	}
	delay := time.Duration(min(secs, politeMaxCrawlDelay.Seconds()) * float64(time.Second))
	if r.us {
		r.forUs = max(r.forUs, delay)
	}
	if r.all {
		r.forAll = max(r.forAll, delay)
	}
}
