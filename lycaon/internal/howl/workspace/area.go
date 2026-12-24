// Package workspace binds session-private database names to committed root identities.
package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync/atomic"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/howl/shell"
)

// Scope must be supplied by the session owner, never command text. Actor identifies
// the isolated analytical view (including the worker or branch when applicable).
type Scope struct{ Project, Session, Actor, Principal string }

// Root.ID is the registry's unique attachment UUID. Reattachment always allocates
// a fresh one. Authority is a monotonic root-specific stamp advanced by every move, rename,
// restriction and overlay replacement, including a move that is later reversed.
type Root struct {
	ID, Label, Variable, Authority string
	Visible, ReadOnly, Frozen      bool
	// Unread says why a visible folder could not be checked. Its database is
	// named and stays closed.
	Unread string
}

// NameChange retires a spelling at a committed registry generation.
type NameChange struct {
	ID, Label  string
	Detached   bool
	Generation int64
}

// Inventory includes hidden roots so temporary restriction is distinct from detach.
type Inventory struct {
	Namespace string
	Changes   []NameChange
	// Reserve binds a validated projection name before leaving the registry lock.
	Retired    map[string]struct{}
	Reserve    func(string) error
	Generation int64
	Scope      Scope
	Roots      []Root
}

// Registry supplies a committed inventory and holds its mutation guard until
// the callback returns. Implementations must never invoke the callback twice.
type Registry interface {
	WithInventory(context.Context, func(Inventory) error) error
}

// RecordsName is the reserved entry that holds session records. It is not a
// root: it has no backing storage and every frame includes it.
const RecordsName = "records.db"

// PreviewPrefix is the reserved filename prefix for preview databases.
const PreviewPrefix = "preview-"

// ReservedOperand reports whether a normalized database filename collides with
// the reserved records entry or preview-* namespace.
func ReservedOperand(name string) bool {
	lower := strings.ToLower(name)
	if lower == RecordsName {
		return true
	}
	return strings.HasPrefix(lower, PreviewPrefix) && strings.HasSuffix(lower, ".db")
}

// Entry is an authorized name at one map generation. Key alone confers no access.
type Entry struct {
	Key, Name, Label string
	root             Root
	records          bool
}

// Records reports the reserved records entry, which has no root.
func (e Entry) Records() bool { return e.records }

type Area struct {
	registry  Registry
	directory *Directory
	ledger    *Ledger
	scope     Scope
}

func New(registry Registry, ledger *Ledger, scope Scope) (*Area, error) {
	if registry == nil || ledger == nil || scope.Project == "" || scope.Session == "" || scope.Actor == "" {
		return nil, ErrUnavailable
	}
	return &Area{registry: registry, ledger: ledger, scope: scope}, nil
}

// Capture pins the actor's visible entries for one command or provider request.
func (a *Area) Capture(ctx context.Context) (*Frame, error) {
	var frame *Frame
	err := a.registry.WithInventory(ctx, func(inv Inventory) error {
		if inv.Scope != a.scope {
			return ErrUnavailable
		}
		if a.directory != nil {
			release, err := a.directory.pin(ctx, false)
			if err != nil {
				return err
			}
			defer release()
		}
		// The inventory already fixed the caller's authority, so the ledger
		// can only fail to record or read the names.
		list, err := a.ledger.resolve(ctx, inv)
		if err != nil {
			return Unreadable(err)
		}
		if inv.Reserve != nil {
			if err := inv.Reserve(list.namespace); err != nil {
				return Unreadable(err)
			}
		}
		frame = &Frame{area: a, epoch: inv.Generation, entries: list.entries, records: list.records, namespace: list.namespace}
		if a.directory != nil {
			a.directory.writes.refresh(frame)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if frame == nil {
		return nil, unreadable("registry returned no inventory")
	}
	return frame, nil
}

type Frame struct {
	linkChecks atomic.Int64
	area       *Area
	epoch      int64
	namespace  string
	entries    []Entry
	records    Entry
}

func (f *Frame) Namespace() string { return f.namespace }
func (f *Frame) Epoch() int64      { return f.epoch }

// Entries lists root entries only. The records entry is reached by name.
func (f *Frame) Entries() []Entry { return append([]Entry(nil), f.entries...) }
func (f *Frame) Lookup(name string) (Entry, error) {
	if strings.EqualFold(f.records.Name, name) {
		return f.records, nil
	}
	for _, e := range f.entries {
		if Name(e.Name).Matches(name) {
			if e.root.Frozen {
				return Entry{}, ErrMoving
			}
			return e, nil
		}
	}
	return Entry{}, shell.ErrUnknownName
}

// Name is a database entry name. Entry names are unique without regard to
// case, and every route resolves a name that way.
type Name string

// Matches reports whether other names this database.
func (n Name) Matches(other string) bool { return strings.EqualFold(string(n), other) }

// Guard validates all inputs, including historical dependencies not explicitly
// opened on this connection. An unrelated attach or reorder cannot cancel work.
// publish must only commit or hand off a bounded buffer. Never write a pipe
// or wait for human review under this lock.
func (f *Frame) Guard(ctx context.Context, keys []string, publish func() error) error {
	if len(keys) == 0 || publish == nil {
		return ErrUnavailable
	}
	return f.area.registry.WithInventory(ctx, func(inv Inventory) error {
		return f.guard(ctx, inv, keys, publish)
	})
}

// Authorize checks only the caller's authority over one entry, never its
// storage. ErrMoving keeps the entry visible while its root moves. After
// ErrStale only a new capture shows whether the entry is still visible.
func (f *Frame) Authorize(ctx context.Context, key string) error {
	return f.area.registry.WithInventory(ctx, func(inv Inventory) error {
		return f.authorize(ctx, inv, []string{key})
	})
}
func (f *Frame) authorize(ctx context.Context, inv Inventory, keys []string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if inv.Scope != f.area.scope {
		return ErrUnavailable
	}
	current := make(map[string]Root, len(inv.Roots))
	for _, r := range inv.Roots {
		if _, ok := current[r.ID]; ok {
			return unreadable("duplicate root in inventory")
		}
		current[r.ID] = r
	}
	selected := make(map[string]Entry, len(f.entries)+1)
	for _, e := range append([]Entry{f.records}, f.entries...) {
		selected[e.Key] = e
	}
	for _, k := range keys {
		e, ok := selected[k]
		if !ok {
			return ErrUnavailable
		}
		if e.records {
			continue
		}
		r, ok := current[e.root.ID]
		if !ok || !r.Visible {
			return ErrStale
		}
		if r.Unread != "" {
			return fmt.Errorf("%w: %s", ErrFolderUnread, r.Unread)
		}
		if inv.Generation < f.epoch || inv.Namespace != "" && inv.Namespace != f.namespace || inv.occupied(f.namespace) {
			return ErrStale
		}
		if r.Frozen || e.root.Frozen {
			return ErrMoving
		}
		captured := e.root
		captured.Unread = ""
		if r != captured {
			return ErrStale
		}
	}
	return nil
}
func (f *Frame) guard(ctx context.Context, inv Inventory, keys []string, publish func() error) error {
	if err := f.authorize(ctx, inv, keys); err != nil {
		return err
	}
	if d := f.area.directory; d != nil {
		release, err := d.pin(ctx, false)
		if err != nil {
			return err
		}
		defer release()
		if err := d.validateImages(keys); err != nil {
			return err
		}
	}
	return publish()
}

func (inv Inventory) occupied(name string) bool {
	for old := range inv.Retired {
		if strings.EqualFold(old, name) {
			return true
		}
	}
	for _, r := range inv.Roots {
		if strings.EqualFold(r.Label, name) || strings.EqualFold(r.Variable, name) {
			return true
		}
	}
	return false
}

func opaque(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		fmt.Fprintf(h, "%d:", len(p))
		h.Write([]byte(p))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Encode portable ASCII names without depending on platform case or normalization.
func basename(label, key string) (string, error) {
	if !utf8.ValidString(label) || label == "" {
		return "", unreadable("invalid root label")
	}
	first, _, _ := strings.Cut(label, ".")
	upper := strings.ToUpper(strings.TrimRight(first, " "))
	reserved := upper == "CON" || upper == "PRN" || upper == "AUX" || upper == "NUL" ||
		(len(upper) == 4 && (strings.HasPrefix(upper, "COM") || strings.HasPrefix(upper, "LPT")) && upper[3] >= '1' && upper[3] <= '9')
	var b strings.Builder
	for i := 0; i < len(label); i++ {
		c := label[i]
		if c >= 32 && c < 127 && !strings.ContainsRune("%/\\:*?\"<>|`", rune(c)) &&
			!(i == 0 && (reserved || c == '.')) && !(i == len(label)-1 && (c == '.' || c == ' ')) {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
		if b.Len() > 210 {
			return b.String() + "~" + key[:24] + ".db", nil
		}
	}
	return b.String() + ".db", nil
}

// safeRootBase strips a trailing .db for reserved-namespace comparison and
// moves colliding preview-* stems outside the preview-* namespace so collision
// suffixes never remain inside preview-*.db.
func safeRootBase(encoded string) (stem string, forcedSuffix bool) {
	raw := strings.TrimSuffix(encoded, ".db")
	if strings.HasSuffix(strings.ToLower(raw), ".db") {
		trimmed := raw[:len(raw)-len(".db")]
		if ReservedOperand(trimmed + ".db") {
			raw = trimmed
		}
	}
	lower := strings.ToLower(raw)
	if lower == strings.TrimSuffix(RecordsName, ".db") {
		return raw, true
	}
	if strings.HasPrefix(lower, PreviewPrefix) {
		return "root-" + raw, true
	}
	return raw, false
}
