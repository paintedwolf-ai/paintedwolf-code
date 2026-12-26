// Package webindex stores rebuildable page and anchor search data.
// Callers verify indexed candidates before presenting them.
package webindex

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/observability"
)

//go:embed schema.sql
var schemaFS embed.FS

var logger = observability.LazyComponent("webindex")

const (
	// schemaVersion recreates the rebuildable cache on mismatch.
	schemaVersion = 1

	fileMode = 0o600

	// Row and byte limits use recency eviction.
	maxDocs       = 50_000
	maxIndexBytes = 128 << 20
	evictEvery    = 256
	// evictChunk bounds each byte-eviction pass.
	evictChunk = 512

	// Anchor limits retain the newest observations per URL.
	maxAnchorsPerDoc    = 12
	maxAnchorRowsPerDoc = 32

	// opQueueSize bounds the lossy writer backlog.
	opQueueSize = 512

	// MaxActivityRows caps the warming activity log by recency.
	MaxActivityRows = 200
)

// slowThreshold controls operation timing logs.
const slowThreshold = 100 * time.Millisecond

// Earned origin dominates warmed origin.
const (
	OriginEarned = "earned"
	OriginWarmed = "warmed"
)

func normalizeOrigin(origin string) string {
	if origin == OriginWarmed {
		return OriginWarmed
	}
	return OriginEarned
}

// Store uses one async writer and a read-only query pool.
type Store struct {
	db     *sql.DB // single-connection handle used by the writer goroutine
	readDB *sql.DB // read-only pool for all query paths
	ops    chan queuedWrite

	// writes ends when the index closes, and writerEnded once the writer has
	// returned.
	writes      context.Context
	endWrites   context.CancelFunc
	writerEnded chan struct{}

	// sinceEviction counts page writes and belongs to the writer.
	sinceEviction int

	// Writer and search metrics are updated concurrently.
	writesApplied  atomic.Int64
	writesDropped  atomic.Int64
	writesFailed   atomic.Int64
	queueHighWater atomic.Int64
	dropWarned     atomic.Bool
	failWarned     atomic.Bool
	lastEvictMs    atomic.Int64
	lastEvictRows  atomic.Int64
	lastEvictBytes atomic.Int64
	lastSearchMs   atomic.Int64
	maxSearchMs    atomic.Int64
}

// Page is one fetched page's indexable metadata.
type Page struct {
	URL         string
	Host        string
	Title       string
	Description string
	Published   time.Time
	// Verified marks pages that passed relevance verification.
	Verified bool
	// Origin is OriginEarned (default) or OriginWarmed.
	Origin string
}

// Doc is one index search result.
type Doc struct {
	URL         string
	Host        string
	Title       string
	Description string
	Anchors     string
	Published   time.Time
	Verified    bool
	// Origin is OriginEarned or OriginWarmed — the row's provenance.
	Origin string
}

// errClosed refuses a required write once the index closes.
var errClosed = errors.New("web index is closed")

// Close takes no new writes, cancels the one that runs, and drops the queued
// ones: every entry can be rebuilt. It returns with ctx when the running write
// has not ended by then; a later call finishes the close.
func (s *Store) Close(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.endWrites()
	select {
	case <-s.writerEnded:
	case <-ctx.Done():
		return fmt.Errorf("end the running web index write: %w", ctx.Err())
	}
	return errors.Join(s.db.Close(), s.readDB.Close())
}

// queuedWrite reports its cache-write error to the writer goroutine.
type queuedWrite struct {
	ctx   context.Context
	apply func(context.Context, *sql.DB) error
}

// writeQueued applies queued writes until the index closes.
func (s *Store) writeQueued() {
	defer close(s.writerEnded)
	for {
		select {
		case <-s.writes.Done():
			return
		case op := <-s.ops:
			if s.writes.Err() != nil {
				return
			}
			s.apply(op)
		}
	}
}

func (s *Store) apply(op queuedWrite) {
	if op.ctx.Err() != nil {
		return // its caller has left
	}
	start := time.Now()
	ctx, cancel := context.WithCancel(s.writes)
	defer cancel()
	defer context.AfterFunc(op.ctx, cancel)()
	err := op.apply(ctx, s.db)
	if err != nil && s.writes.Err() == nil {
		s.writesFailed.Add(1)
		// Report the first write failure from the rebuildable queue.
		if s.failWarned.CompareAndSwap(false, true) {
			logger.Warn("web index write failed; search data is degraded until it succeeds again", "error", err)
		}
	}
	s.writesApplied.Add(1)
	if d := time.Since(start); d > slowThreshold {
		logger.Debug("slow web index writer op", "duration_ms", d.Milliseconds())
	}
}

// enqueue drops cache writes when the backlog is full or the index is closed.
// A queued write outlives its caller.
func (s *Store) enqueue(ctx context.Context, op func(context.Context, *sql.DB) error) {
	if s == nil || s.writes.Err() != nil {
		return
	}
	select {
	case s.ops <- queuedWrite{context.WithoutCancel(ctx), op}:
		raiseMax(&s.queueHighWater, int64(len(s.ops)))
	default:
		s.writesDropped.Add(1)
		// Report queue loss once per process.
		if s.dropWarned.CompareAndSwap(false, true) {
			logger.Warn("web index write queue full; overflow writes are being dropped", "queue_size", opQueueSize)
		}
	}
}

// raiseMax records a new maximum atomically.
func raiseMax(a *atomic.Int64, n int64) {
	for {
		cur := a.Load()
		if n <= cur || a.CompareAndSwap(cur, n) {
			return
		}
	}
}

// Flush blocks until every write queued before the call has been applied, or
// the index closes.
func (s *Store) Flush() {
	_ = s.syncWrite(context.Background(), func(context.Context, *sql.DB) error { return nil })
}

// syncWrite waits for a required writer operation, which ends with the caller
// or with the index.
func (s *Store) syncWrite(ctx context.Context, op func(context.Context, *sql.DB) error) error {
	if s == nil {
		return nil
	}
	if s.writes.Err() != nil {
		return errClosed
	}
	done := make(chan error, 1)
	write := queuedWrite{ctx, func(ctx context.Context, db *sql.DB) error {
		done <- op(ctx, db)
		return nil
	}}
	select {
	case s.ops <- write:
		raiseMax(&s.queueHighWater, int64(len(s.ops)))
	case <-s.writes.Done():
		return errClosed
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-s.writerEnded:
	}
	select {
	case err := <-done:
		return err
	default:
		return errClosed
	}
}

// QueuePage records a fetched page's metadata asynchronously.
func (s *Store) QueuePage(ctx context.Context, p Page) {
	p.URL = strings.TrimSpace(p.URL)
	if p.URL == "" {
		return
	}
	if p.Host == "" {
		p.Host = hostOf(p.URL)
	}
	p.Title = NormalizeWebTextForStorage(p.Title, 0)
	p.Description = NormalizeWebTextForStorage(p.Description, 0)
	now := time.Now().Unix()
	origin := normalizeOrigin(p.Origin)
	s.enqueue(ctx, func(ctx context.Context, db *sql.DB) error {
		var published any
		if !p.Published.IsZero() {
			published = p.Published.Unix()
		}
		// Count warmed pages verified by an earned search.
		if origin == OriginEarned && p.Verified {
			var prior string
			if err := db.QueryRowContext(ctx, `SELECT origin FROM docs WHERE url = ?`, p.URL).Scan(&prior); err == nil && prior == OriginWarmed {
				if _, err := db.ExecContext(ctx, `INSERT INTO stats (key, value) VALUES ('warm_hits', 1)
					ON CONFLICT(key) DO UPDATE SET value = value + 1`); err != nil {
					return fmt.Errorf("record warm hit: %w", err)
				}
			}
		}
		_, err := db.ExecContext(ctx, `
			INSERT INTO docs (url, host, title, description, published_at, fetched_at, verified, origin, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(url) DO UPDATE SET
				host = excluded.host,
				title = CASE WHEN excluded.title != '' THEN excluded.title ELSE docs.title END,
				description = CASE WHEN excluded.description != '' THEN excluded.description ELSE docs.description END,
				published_at = COALESCE(excluded.published_at, docs.published_at),
				fetched_at = excluded.fetched_at,
				verified = MAX(docs.verified, excluded.verified),
				origin = CASE WHEN docs.origin = 'earned' OR excluded.origin = 'earned' THEN 'earned' ELSE 'warmed' END,
				updated_at = excluded.updated_at`,
			p.URL, p.Host, strings.TrimSpace(p.Title), strings.TrimSpace(p.Description),
			published, now, boolInt(p.Verified), origin, now)
		if err != nil {
			return fmt.Errorf("upsert web index doc: %w", err)
		}
		if err := s.refreshFTS(ctx, db, p.URL); err != nil {
			return err
		}
		s.maybeEvict(ctx, db)
		return nil
	})
}

// QueueAnchors records searchable anchor text for a URL.
func (s *Store) QueueAnchors(ctx context.Context, target string, texts []string, origin string) {
	target = strings.TrimSpace(target)
	if target == "" || len(texts) == 0 {
		return
	}
	host := hostOf(target)
	now := time.Now().Unix()
	org := normalizeOrigin(origin)
	s.enqueue(ctx, func(ctx context.Context, db *sql.DB) error {
		if _, err := db.ExecContext(ctx, `
			INSERT INTO docs (url, host, origin, updated_at) VALUES (?, ?, ?, ?)
			ON CONFLICT(url) DO UPDATE SET
				origin = CASE WHEN docs.origin = 'earned' OR excluded.origin = 'earned' THEN 'earned' ELSE 'warmed' END,
				updated_at = excluded.updated_at`,
			target, host, org, now); err != nil {
			return fmt.Errorf("upsert anchor host doc: %w", err)
		}
		for _, text := range texts {
			text = NormalizeWebTextForStorage(text, 0)
			if text == "" {
				continue
			}
			if _, err := db.ExecContext(ctx, `INSERT INTO anchors (url, text, seen_at) VALUES (?, ?, ?)
				ON CONFLICT(url, text) DO UPDATE SET seen_at = excluded.seen_at`,
				target, text, now); err != nil {
				return fmt.Errorf("insert anchor: %w", err)
			}
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM anchors WHERE url = ? AND text NOT IN (
			SELECT text FROM anchors WHERE url = ? ORDER BY seen_at DESC LIMIT ?)`,
			target, target, maxAnchorRowsPerDoc); err != nil {
			return fmt.Errorf("cap anchor rows: %w", err)
		}
		if _, err := db.ExecContext(ctx, `
			UPDATE docs SET anchors = COALESCE((
				SELECT group_concat(text, ' — ') FROM (
					SELECT text FROM anchors WHERE url = ? ORDER BY seen_at DESC LIMIT ?
				)
			), '') WHERE url = ?`, target, maxAnchorsPerDoc, target); err != nil {
			return fmt.Errorf("project anchors onto doc: %w", err)
		}
		if err := s.refreshFTS(ctx, db, target); err != nil {
			return err
		}
		s.maybeEvict(ctx, db)
		return nil
	})
}

func (s *Store) refreshFTS(ctx context.Context, db *sql.DB, url string) error {
	if _, err := db.ExecContext(ctx, `DELETE FROM docs_fts WHERE url = ?`, url); err != nil {
		return fmt.Errorf("clear fts row: %w", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO docs_fts (url, title, description, anchors)
		SELECT url, title, description, anchors FROM docs WHERE url = ?`, url); err != nil {
		return fmt.Errorf("rebuild fts row: %w", err)
	}
	return nil
}

// QueueDelete removes a URL and its search data.
func (s *Store) QueueDelete(ctx context.Context, url string) {
	url = strings.TrimSpace(url)
	if url == "" {
		return
	}
	s.enqueue(ctx, func(ctx context.Context, db *sql.DB) error {
		if _, err := db.ExecContext(ctx, `DELETE FROM docs_fts WHERE url = ?`, url); err != nil {
			return fmt.Errorf("delete fts row: %w", err)
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM anchors WHERE url = ?`, url); err != nil {
			return fmt.Errorf("delete anchors: %w", err)
		}
		if _, err := db.ExecContext(ctx, `DELETE FROM docs WHERE url = ?`, url); err != nil {
			return fmt.Errorf("delete doc: %w", err)
		}
		return nil
	})
}

// Search returns ranked candidates for verification. Equal matches prefer the
// most recently fetched content; a URL known only from anchors has none.
func (s *Store) Search(ctx context.Context, query string, limit int) ([]Doc, error) {
	if s == nil {
		return nil, nil
	}
	match := ftsQuery(query)
	if match == "" || limit <= 0 {
		return nil, nil
	}
	start := time.Now()
	defer func() {
		ms := time.Since(start).Milliseconds()
		s.lastSearchMs.Store(ms)
		raiseMax(&s.maxSearchMs, ms)
		if ms > slowThreshold.Milliseconds() {
			logger.Debug("slow web index search", "duration_ms", ms)
		}
	}()
	rows, err := s.readDB.QueryContext(ctx, `
		SELECT d.url, d.host, d.title, d.description, d.anchors,
		       COALESCE(d.published_at, 0), d.verified, d.origin
		FROM docs_fts f JOIN docs d ON d.url = f.url
		WHERE docs_fts MATCH ?
		ORDER BY bm25(docs_fts), d.fetched_at DESC, d.url
		LIMIT ?`, match, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Doc
	for rows.Next() {
		var d Doc
		var published int64
		var verified int
		if err := rows.Scan(&d.URL, &d.Host, &d.Title, &d.Description, &d.Anchors, &published, &verified, &d.Origin); err != nil {
			return nil, err
		}
		if published > 0 {
			d.Published = time.Unix(published, 0)
		}
		d.Verified = verified != 0
		out = append(out, d)
	}
	return out, rows.Err()
}

// ftsQuery combines a quoted phrase with quoted individual tokens.
func ftsQuery(query string) string {
	fields := strings.Fields(strings.ToLower(query))
	tokens := make([]string, 0, len(fields))
	for _, f := range fields {
		f = strings.Trim(f, ".,;:!?\"'()[]{}")
		f = strings.ReplaceAll(f, `"`, "")
		if f != "" {
			tokens = append(tokens, f)
		}
	}
	if len(tokens) == 0 {
		return ""
	}
	parts := make([]string, 0, len(tokens)+1)
	if len(tokens) > 1 {
		parts = append(parts, `"`+strings.Join(tokens, " ")+`"`)
	}
	for _, tok := range tokens {
		parts = append(parts, `"`+tok+`"`)
	}
	return strings.Join(parts, " OR ")
}

func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
