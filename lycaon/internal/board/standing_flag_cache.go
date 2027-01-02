package board

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/standingpatterns"
)

type standingFlagCacheRow struct {
	epoch     repochange.Epoch
	rulesHash string
	flags     []standingpatterns.FlagCount
	// verified records that the load ran under complete watch coverage and
	// no change arrived before it finished.
	verified bool
	loadedAt time.Time
}

// standingFlagCache publishes the latest standing-pattern counts per project
// without holding board assembly on the walk that produces them.
type standingFlagCache struct {
	mu      sync.Mutex
	rows    map[string]standingFlagCacheRow
	order   []string
	warming map[string]struct{}
	load    func(context.Context, string, []standingpatterns.Pattern) []standingpatterns.FlagCount
	now     func() time.Time
	ctx     context.Context
	cancel  context.CancelFunc
	warms   sync.WaitGroup
}

const standingFlagProjectCap = 32

func newStandingFlagCache(load func(context.Context, string, []standingpatterns.Pattern) []standingpatterns.FlagCount) *standingFlagCache {
	ctx, cancel := context.WithCancel(context.Background())
	return &standingFlagCache{
		rows:    make(map[string]standingFlagCacheRow),
		warming: make(map[string]struct{}),
		load:    load,
		now:     time.Now,
		ctx:     ctx,
		cancel:  cancel,
	}
}

// peekOrWarm returns the published flags without blocking. Under complete
// coverage only a load verified at the current epoch is served. Without
// complete coverage the epoch cannot prove freshness, so the last load is
// served and revalidated on the same interval as other incomplete roots.
func (c *standingFlagCache) peekOrWarm(ctx context.Context, projectDir string, rules []standingpatterns.Pattern) []standingpatterns.FlagCount {
	epoch := repochange.CurrentEpoch(projectDir)
	complete := repochange.Coverage(projectDir).Complete
	rulesHash := standingRulesHash(rules)
	c.mu.Lock()
	defer c.mu.Unlock()
	row, ok := c.rows[projectDir]
	ok = ok && row.rulesHash == rulesHash
	var serve []standingpatterns.FlagCount
	warm := !ok
	switch {
	case !ok:
	case complete:
		if row.verified && row.epoch == epoch && repochange.EpochCurrent(projectDir, epoch) {
			serve = row.flags
		} else {
			warm = true
		}
	default:
		serve = row.flags
		warm = c.now().Sub(row.loadedAt) >= repochange.CoverageRevalidationInterval
	}
	if ok {
		c.touchLocked(projectDir)
	}
	if warm && ctx.Err() == nil {
		c.warmLocked(projectDir, rules, rulesHash, epoch, complete)
	}
	return slices.Clone(serve)
}

// warmLocked starts at most one load per project and rules.
func (c *standingFlagCache) warmLocked(projectDir string, rules []standingpatterns.Pattern, rulesHash string, epoch repochange.Epoch, complete bool) {
	key := projectDir + "\x00" + rulesHash
	if _, busy := c.warming[key]; busy || c.ctx.Err() != nil {
		return
	}
	c.warming[key] = struct{}{}
	c.warms.Go(func() {
		row := c.loadRow(projectDir, rules, epoch, complete)
		row.rulesHash = rulesHash
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.warming, key)
		if c.ctx.Err() != nil {
			return
		}
		c.storeLocked(projectDir, row)
	})
}

// loadRow counts the flags. The row is verified only if a complete watch
// covered the whole load and the epoch did not move.
func (c *standingFlagCache) loadRow(projectDir string, rules []standingpatterns.Pattern, epoch repochange.Epoch, complete bool) standingFlagCacheRow {
	flags := c.load(c.ctx, projectDir, rules)
	verified := complete && repochange.Coverage(projectDir).Complete && repochange.EpochCurrent(projectDir, epoch)
	return standingFlagCacheRow{epoch: epoch, flags: slices.Clone(flags), verified: verified, loadedAt: c.now()}
}

// drain stops new loads, cancels running ones and waits for them to return.
func (c *standingFlagCache) drain(ctx context.Context) error {
	c.mu.Lock()
	c.cancel()
	c.mu.Unlock()
	done := make(chan struct{})
	go func() {
		c.warms.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *standingFlagCache) storeLocked(projectDir string, row standingFlagCacheRow) {
	c.rows[projectDir] = row
	c.touchLocked(projectDir)
	for len(c.order) > standingFlagProjectCap {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.rows, oldest)
	}
}

func (c *standingFlagCache) touchLocked(projectDir string) {
	for index, existing := range c.order {
		if existing != projectDir {
			continue
		}
		c.order = append(c.order[:index], c.order[index+1:]...)
		break
	}
	c.order = append(c.order, projectDir)
}

func standingRulesHash(rules []standingpatterns.Pattern) string {
	raw, err := json.Marshal(rules)
	if err != nil {
		panic(fmt.Sprintf("marshal standing-pattern rules: %v", err))
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
