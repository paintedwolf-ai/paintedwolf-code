package sourcecatalog

import (
	"context"
	"database/sql"
	"errors"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/repochange"
)

const treeOverlayCleanupTimeout = 30 * time.Second

const treeOverlaySchema = `
CREATE TABLE IF NOT EXISTS tree_overlay_nodes (
 projection TEXT NOT NULL, path TEXT NOT NULL, parent TEXT NOT NULL, depth INTEGER NOT NULL,
 directory INTEGER NOT NULL, visible INTEGER NOT NULL DEFAULT 0, virtual INTEGER NOT NULL DEFAULT 0,
 weight INTEGER NOT NULL DEFAULT 0, suppress_empty INTEGER NOT NULL DEFAULT 0,
 PRIMARY KEY(projection,path)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS tree_overlay_depth ON tree_overlay_nodes(projection,depth,path);
`

type OverlayNode struct {
	Path, Parent                               string
	Depth                                      int
	Directory, Visible, Virtual, SuppressEmpty bool
	Weight                                     int64
}

// TreeOverlay stores sparse review paths and their projected additions. Its
// weighted pages are immutable after publication and need no retained read transaction.
type TreeOverlay struct {
	db      *sql.DB
	store   *indexStore
	id      string
	release func()
	once    sync.Once
}

func (c *Directories) NewTreeOverlay(ctx context.Context, projectID string, root Root) (*TreeOverlay, error) {
	store, err := c.trees.indexStore(ctx, projectID, root)
	if err != nil {
		return nil, err
	}
	return newTreeOverlay(ctx, store)
}

func newTreeOverlay(ctx context.Context, store *indexStore) (*TreeOverlay, error) {
	db, release, err := store.stores.Directories.acquirePresentation(ctx)
	if err != nil {
		return nil, err
	}
	store.mu.Lock()
	if store.retired {
		store.mu.Unlock()
		release()
		return nil, pagedview.ErrExpired
	}
	store.overlays++
	store.mu.Unlock()
	return &TreeOverlay{db: db, store: store, id: uuid.NewString(), release: func() {
		store.mu.Lock()
		store.overlays--
		store.mu.Unlock()
		store.stores.reapStore(store.treeKey, store)
		release()
	}}, nil
}

func (o *TreeOverlay) Close() { o.once.Do(o.release) }

func (o *TreeOverlay) Add(ctx context.Context, nodes []OverlayNode) error {
	if len(nodes) > pagedview.MaxRows {
		return pagedview.ErrRange
	}
	unwrite, err := o.store.writer.Write(ctx, o.store.writable)
	if err != nil {
		return err
	}
	defer unwrite()
	tx, err := o.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, node := range nodes {
		if node.Path == "" || node.Path != path.Clean(node.Path) || strings.HasPrefix(node.Path, "/") || node.Path == ".." || strings.HasPrefix(node.Path, "../") || node.Weight < 0 {
			return pagedview.ErrRange
		}
		if repochange.IsPrivatePath(filepath.Join(o.store.root.Path, filepath.FromSlash(node.Path))) {
			return pagedview.ErrRange
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO tree_overlay_nodes(projection,path,parent,depth,directory) VALUES(?,?,?,?,?)`, o.id, node.Path, node.Parent, node.Depth, node.Directory); err != nil {
			return err
		}
		// A path that contains another deleted path presents as a virtual directory.
		if node.Directory {
			if _, err := tx.ExecContext(ctx, "UPDATE tree_overlay_nodes SET directory=1 WHERE projection=? AND path=?", o.id, node.Path); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func scanOverlayNode(row interface{ Scan(...any) error }) (OverlayNode, error) {
	var node OverlayNode
	err := row.Scan(&node.Path, &node.Parent, &node.Depth, &node.Directory, &node.Visible, &node.Virtual, &node.Weight, &node.SuppressEmpty)
	return node, err
}

const overlayColumns = "path,parent,depth,directory,visible,virtual,weight,suppress_empty"

func (o *TreeOverlay) Node(ctx context.Context, rel string) (OverlayNode, error) {
	node, err := scanOverlayNode(o.db.QueryRowContext(ctx, "SELECT "+overlayColumns+" FROM tree_overlay_nodes WHERE projection=? AND path=?", o.id, rel))
	if errors.Is(err, sql.ErrNoRows) {
		err = pagedview.ErrMissing
	}
	return node, err
}

// Level gives the builder bounded parent-first or child-first batches.
func (o *TreeOverlay) Level(ctx context.Context, depth int, after string) ([]OverlayNode, error) {
	rows, err := o.db.QueryContext(ctx, "SELECT "+overlayColumns+" FROM tree_overlay_nodes WHERE projection=? AND depth=? AND path>? ORDER BY path LIMIT ?", o.id, depth, after, pagedview.MaxRows)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	nodes := make([]OverlayNode, 0, pagedview.MaxRows)
	for rows.Next() {
		node, err := scanOverlayNode(rows)
		if err != nil {
			return nil, err
		}
		nodes = append(nodes, node)
	}
	return nodes, rows.Err()
}
func (o *TreeOverlay) Depth(ctx context.Context) (int, error) {
	var depth int
	err := o.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(depth),0) FROM tree_overlay_nodes WHERE projection=?", o.id).Scan(&depth)
	return depth, err
}

func (o *TreeOverlay) Classify(ctx context.Context, nodes []OverlayNode) error {
	return o.change(ctx, nodes, false)
}
func (o *TreeOverlay) Weigh(ctx context.Context, nodes []OverlayNode) error {
	return o.change(ctx, nodes, true)
}
func (o *TreeOverlay) change(ctx context.Context, nodes []OverlayNode, weights bool) error {
	if len(nodes) > pagedview.MaxRows {
		return pagedview.ErrRange
	}
	unwrite, err := o.store.writer.Write(ctx, o.store.writable)
	if err != nil {
		return err
	}
	defer unwrite()
	tx, err := o.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, node := range nodes {
		if node.Weight < 0 {
			return pagedview.ErrWeight
		}
		if _, err := tx.ExecContext(ctx, "UPDATE tree_overlay_nodes SET visible=?,virtual=?,weight=?,suppress_empty=? WHERE projection=? AND path=?", node.Visible, node.Virtual, node.Weight, node.SuppressEmpty, o.id, node.Path); err != nil {
			return err
		}
		if weights && node.Visible && node.Path != "." {
			// Overlay pages are private until publication, so one generation suffices.
			pages := newRangeWriter(tx, nil)
			index, _, err := pages.Open(ctx, o.id, node.Parent)
			if err != nil {
				return err
			}
			key := OverlayOrder(node)
			if err := index.Set(ctx, pagedview.RangeItem[TreeItem]{Key: key, Value: TreeItem{Path: node.Path}, Weight: node.Weight}); err != nil {
				return err
			}
			if err := pages.Save(ctx, o.id, node.Parent, index, DirectoryState{}); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func OverlayOrder(node OverlayNode) string {
	key := DirectoryOrder(path.Base(node.Path), node.Directory)
	if node.Virtual {
		return "2" + key
	}
	return key
}

func (o *TreeOverlay) Children(ctx context.Context, dir string) (*pagedview.RangeIndex[TreeItem], error) {
	index, _, err := newRangeReader(o.db, nil).Open(ctx, o.id, dir)
	return index, err
}

// overlayReleaseStatements drain every table of treeOverlaySchema and
// rangeSchema owned by one overlay, in batches and in release order.
var overlayReleaseStatements = []struct{ table, statement string }{
	{"tree_overlay_nodes", "DELETE FROM tree_overlay_nodes WHERE projection=? AND path IN (SELECT path FROM tree_overlay_nodes WHERE projection=? LIMIT 1000)"},
	{"range_pages", "DELETE FROM range_pages WHERE scope=? AND id IN (SELECT id FROM range_pages WHERE scope=? LIMIT 1000)"},
	{"range_roots", "DELETE FROM range_roots WHERE scope=? AND name IN (SELECT name FROM range_roots WHERE scope=? LIMIT 1000)"},
}

func (o *TreeOverlay) Release(ctx context.Context) error {
	for _, release := range overlayReleaseStatements {
		if err := o.deleteBatches(ctx, release.statement); err != nil {
			return err
		}
	}
	return nil
}

func (o *TreeOverlay) deleteBatches(ctx context.Context, statement string) error {
	for {
		unwrite, err := o.store.writer.Write(ctx, o.store.writable)
		if err != nil {
			return err
		}
		result, err := o.db.ExecContext(ctx, statement, o.id, o.id)
		unwrite()
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil || count == 0 {
			return err
		}
	}
}

// FactFingerprint excludes derived visibility and weights from the retained facts.
func (o *TreeOverlay) FactFingerprint(ctx context.Context) (pagedview.Fingerprint, error) {
	depth, err := o.Depth(ctx)
	if err != nil {
		return pagedview.Fingerprint{}, err
	}
	var result pagedview.Fingerprint
	for level := 0; level <= depth; level++ {
		after := ""
		for {
			nodes, err := o.Level(ctx, level, after)
			if err != nil {
				return pagedview.Fingerprint{}, err
			}
			if len(nodes) == 0 {
				break
			}
			for _, node := range nodes {
				result = result.Combine(TreeRowFingerprint(node.Path, "review-fact", false, node.Directory, ""))
			}
			after = nodes[len(nodes)-1].Path
		}
	}
	return result, nil
}

// Fork copies sparse facts in bounded transactions, leaving projected weights
// behind. An accepted disclosure gets independent immutable range pages.
func (o *TreeOverlay) Fork(ctx context.Context) (*TreeOverlay, error) {
	next, err := newTreeOverlay(ctx, o.store)
	if err != nil {
		return nil, err
	}
	after := ""
	for {
		last, count, err := o.copyFactBatch(ctx, next, after)
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), treeOverlayCleanupTimeout)
			_ = next.Release(cleanup)
			cancel()
			next.Close()
			return nil, err
		}
		if count == 0 {
			return next, nil
		}
		after = last
	}
}

func (o *TreeOverlay) copyFactBatch(ctx context.Context, next *TreeOverlay, after string) (string, int64, error) {
	unwrite, err := o.store.writer.Write(ctx, o.store.writable)
	if err != nil {
		return "", 0, err
	}
	defer unwrite()
	tx, err := o.db.BeginTx(ctx, nil)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx, `INSERT INTO tree_overlay_nodes(projection,path,parent,depth,directory)
 SELECT ?,path,parent,depth,directory FROM tree_overlay_nodes WHERE projection=? AND path>? ORDER BY path LIMIT ?`, next.id, o.id, after, pagedview.MaxRows)
	if err != nil {
		return "", 0, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return "", 0, err
	}
	if count == 0 {
		return "", 0, nil
	}
	var last string
	if err := tx.QueryRowContext(ctx, "SELECT path FROM tree_overlay_nodes WHERE projection=? ORDER BY path DESC LIMIT 1", next.id).Scan(&last); err != nil {
		return "", 0, err
	}
	return last, count, tx.Commit()
}

type cachedOverlayNode struct {
	node    OverlayNode
	missing bool
}

// TreeOverlayReader bounds decoded detail for one immutable overlay read.
type TreeOverlayReader struct {
	overlay  *TreeOverlay
	nodes    *pagedview.Cache[string, cachedOverlayNode]
	children *pagedview.Cache[string, *pagedview.RangeIndex[TreeItem]]
	pages    *pagedview.Cache[uint64, pagedview.RangePage[TreeItem]]
}

func (o *TreeOverlay) Reader() *TreeOverlayReader {
	return &TreeOverlayReader{overlay: o, nodes: pagedview.NewCache[string, cachedOverlayNode](512, 256<<10), children: pagedview.NewCache[string, *pagedview.RangeIndex[TreeItem]](256, 128<<10), pages: pagedview.NewCache[uint64, pagedview.RangePage[TreeItem]](128, 2<<20)}
}
func (r *TreeOverlayReader) Node(ctx context.Context, rel string) (OverlayNode, error) {
	if cached, ok := r.nodes.Get(rel); ok {
		if cached.missing {
			return OverlayNode{}, pagedview.ErrMissing
		}
		return cached.node, nil
	}
	node, err := r.overlay.Node(ctx, rel)
	if err == nil || errors.Is(err, pagedview.ErrMissing) {
		r.nodes.Put(rel, cachedOverlayNode{node: node, missing: err != nil}, int64(192+len(rel)+len(node.Path)+len(node.Parent)))
	}
	return node, err
}
func (r *TreeOverlayReader) Children(ctx context.Context, dir string) (*pagedview.RangeIndex[TreeItem], error) {
	if index, ok := r.children.Get(dir); ok {
		return index, nil
	}
	index, _, err := newRangeReader(r.overlay.db, r.pages).Open(ctx, r.overlay.id, dir)
	if err == nil {
		r.children.Put(dir, index, int64(128+len(dir)))
	}
	return index, err
}
