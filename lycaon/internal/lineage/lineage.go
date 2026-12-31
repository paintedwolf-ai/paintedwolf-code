// Package lineage tracks live process descendants of confined actions via inherited descriptors.
package lineage

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"slices"
	"sync"
	"time"
)

// ChildFD is the descriptor the launched process receives, clear of the ones
// shells assign themselves (3-9) and under the 256-descriptor floor a process
// can expect.
const ChildFD = 199

// ErrUnsupported reports a platform without descendant observation.
var ErrUnsupported = errors.New("process lineage observation is unavailable on this platform")

// memberTTL bounds reuse of a known member set. Attribution reads it far more
// often than descendants appear.
const memberTTL = 250 * time.Millisecond

// scanState coalesces concurrent walks so callers share a walk whose snapshot
// began at or after their arrival.
var scanState = struct {
	mu        sync.Mutex
	running   bool
	started   uint64
	completed uint64
	lastErr   error
	done      chan struct{}
}{}

// retainedRetired bounds how many ended lineages stay resolvable. Past it, the
// oldest is released and its descendants become unattributable.
const retainedRetired = 256

// State is a lineage's relationship to a live owner.
type State string

const (
	// StateLive means an owner still holds this lineage.
	StateLive State = "live"
	// StateRetired means the owning action ended and nothing adopted it.
	StateRetired State = "retired"
)

// ID identifies one action's lineage.
type ID string

// Lineage is the host's handle on the descendants of one launch.
type Lineage struct {
	id ID
	// read is the engine's end; its peer handle identifies descendants.
	read *os.File
	// write is handed to the launched process and closed by the engine after start.
	write *os.File
	// peer is the kernel identity of the write end.
	peer uint64
	// owner names the subject currently accountable for these descendants.
	owner string
	// session is the task session whose action launched these descendants.
	session string

	mu       sync.Mutex
	members  []int
	scanned  time.Time
	helpers  []ProcessIdentity
	state    State
	released bool
}

var registry = struct {
	mu       sync.Mutex
	live     map[ID]*Lineage
	retired  []*Lineage
	lastScan time.Time
}{live: map[ID]*Lineage{}}

// Open creates a lineage owned by subject on behalf of a task session and
// registers it as live.
func Open(subject, session string) (*Lineage, error) {
	if !supported {
		return nil, ErrUnsupported
	}
	read, write, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("lineage pipe: %w", err)
	}
	peer, err := pipePeerHandle(read)
	if err != nil {
		_ = read.Close()
		_ = write.Close()
		return nil, err
	}
	l := &Lineage{id: newID(), read: read, write: write, peer: peer, owner: subject, session: session, state: StateLive}
	registry.mu.Lock()
	registry.live[l.id] = l
	registry.mu.Unlock()
	return l, nil
}

// ID returns the lineage identity. It is never placed in a child environment.
func (l *Lineage) ID() ID {
	if l == nil {
		return ""
	}
	return l.id
}

// Owner names the subject currently accountable for these descendants.
func (l *Lineage) Owner() string {
	if l == nil {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.owner
}

// Session is the task session that launched these descendants; empty for a
// launch no session made.
func (l *Lineage) Session() string {
	if l == nil {
		return ""
	}
	return l.session
}

// State reports whether an owner still holds this lineage.
func (l *Lineage) State() State {
	if l == nil {
		return StateRetired
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state
}

// ChildFile is the descriptor to hand the launched process.
func (l *Lineage) ChildFile() *os.File {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.write
}

// SpawnFile duplicates the descendant marker for one child launch while this
// lineage remains live, allowing multiple launches under one action lease.
func (l *Lineage) SpawnFile() (*os.File, error) {
	if l == nil {
		return nil, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released || l.state != StateLive || l.write == nil {
		return nil, nil
	}
	return dupChildFile(l.write)
}

// Started releases the engine's write end so the pipe reports end-of-file once
// the last descendant exits. It is called after the process starts.
func (l *Lineage) Started() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closeWriteLocked()
}

func (l *Lineage) closeWriteLocked() {
	if l.write != nil {
		_ = l.write.Close()
		l.write = nil
	}
}

// Live reports whether any descendant still holds the descriptor.
func (l *Lineage) Live() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released || l.read == nil {
		return false
	}
	if l.write != nil {
		// The engine still holds a write end, so the pipe cannot report EOF.
		return true
	}
	return pipeHasWriters(l.read)
}

// Survivors returns the descendants still running, from a fresh walk.
func (l *Lineage) Survivors() ([]int, error) {
	if l == nil {
		return nil, nil
	}
	if err := scanAll(); err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released {
		return nil, nil
	}
	return append([]int(nil), l.members...), nil
}

// scanAll refreshes every lineage's members in a walk begun at or after this call.
func scanAll() error {
	scanState.mu.Lock()
	target := scanState.started + 1
	for scanState.completed < target {
		if !scanState.running {
			scanState.running = true
			scanState.started++
			done := make(chan struct{})
			scanState.done = done
			scanState.mu.Unlock()

			err := runScan()

			scanState.mu.Lock()
			scanState.running = false
			scanState.completed = scanState.started
			scanState.lastErr = err
			close(done)
			if err != nil {
				scanState.mu.Unlock()
				return err
			}
			continue
		}
		done := scanState.done
		scanState.mu.Unlock()
		<-done
		scanState.mu.Lock()
		if scanState.completed >= target && scanState.lastErr != nil {
			err := scanState.lastErr
			scanState.mu.Unlock()
			return err
		}
	}
	err := scanState.lastErr
	scanState.mu.Unlock()
	return err
}

func runScan() error {
	registry.mu.Lock()
	candidates := make([]*Lineage, 0, len(registry.live)+len(registry.retired))
	for _, l := range registry.live {
		candidates = append(candidates, l)
	}
	candidates = append(candidates, registry.retired...)
	registry.lastScan = time.Now()
	registry.mu.Unlock()

	handles := make([]uint64, 0, len(candidates))
	scanned := make([]*Lineage, 0, len(candidates))
	for _, l := range candidates {
		l.mu.Lock()
		released, peer := l.released, l.peer
		l.mu.Unlock()
		if released {
			continue
		}
		handles = append(handles, peer)
		scanned = append(scanned, l)
	}
	if len(handles) == 0 {
		return nil
	}
	holders, err := pipeHolders(handles)
	if err != nil {
		return err
	}
	now := time.Now()
	var spent []*Lineage
	for i, l := range scanned {
		l.mu.Lock()
		if !l.released {
			l.members, l.scanned = holders[i], now
		}
		retired := l.state == StateRetired
		l.mu.Unlock()
		// This walk already proved the last descendant is gone, so a retired
		// lineage can give back its descriptor instead of waiting for eviction.
		if retired && len(holders[i]) == 0 {
			spent = append(spent, l)
		}
	}
	for _, l := range spent {
		l.forget()
	}
	return nil
}

// Retire ends the owner's accountability. Descendants keep running and stay
// resolvable so the host can still name where they came from.
func (l *Lineage) Retire() {
	if l == nil {
		return
	}
	l.mu.Lock()
	if l.released || l.state == StateRetired {
		l.closeWriteLocked()
		l.mu.Unlock()
		return
	}
	l.state = StateRetired
	l.closeWriteLocked()
	l.mu.Unlock()

	registry.mu.Lock()
	delete(registry.live, l.id)
	registry.retired = append(registry.retired, l)
	evict := []*Lineage(nil)
	for len(registry.retired) > retainedRetired {
		evict = append(evict, registry.retired[0])
		registry.retired = registry.retired[1:]
	}
	registry.mu.Unlock()
	for _, old := range evict {
		old.release()
	}
}

// release drops the host's last reference. The lineage resolves nothing after it.
func (l *Lineage) release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.released {
		return
	}
	l.released = true
	l.closeWriteLocked()
	if l.read != nil {
		_ = l.read.Close()
		l.read = nil
	}
	l.members, l.helpers = nil, nil
}

// Close retires the lineage and releases it once no descendant survives.
func (l *Lineage) Close() error {
	if l == nil {
		return nil
	}
	l.Retire()
	if !l.Live() {
		l.forget()
	}
	return nil
}

// RecordHelpers keeps the processes the host's own sandbox runs beside a
// program of this launch. They hold nothing for the session, and the host may
// be refused a look at them.
func (l *Lineage) RecordHelpers(pids []int) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.helpers = slices.DeleteFunc(l.helpers, func(p ProcessIdentity) bool { return !p.Current() })
	for _, pid := range pids {
		if helper, ok := processIdentity(pid); ok {
			l.helpers = append(l.helpers, helper)
		}
	}
}

// SessionHelpers lists the sandbox processes beside the session's programs.
func SessionHelpers(session string) []ProcessIdentity {
	var out []ProcessIdentity
	for _, l := range registered() {
		if session == "" || l.session != session {
			continue
		}
		l.mu.Lock()
		out = append(out, l.helpers...)
		l.mu.Unlock()
	}
	return out
}

func (l *Lineage) forget() {
	registry.mu.Lock()
	for i, candidate := range registry.retired {
		if candidate == l {
			registry.retired = append(registry.retired[:i], registry.retired[i+1:]...)
			break
		}
	}
	registry.mu.Unlock()
	l.release()
}

// Of returns the lineage owning pid, live or retired. A pid no recent member set
// names forces one fresh walk before the host concludes it owns nobody.
func Of(pid int) (*Lineage, bool) {
	if pid <= 0 || !supported {
		return nil, false
	}
	if l, ok := holderOf(pid); ok {
		return l, true
	}
	if err := scanAll(); err != nil {
		return nil, false
	}
	return holderOf(pid)
}

// SessionMembers returns, from one fresh walk, every process descended from a
// launch the session made, live or retired.
func SessionMembers(session string) (map[int]struct{}, error) {
	launches, err := SessionLaunches(session)
	if err != nil {
		return nil, err
	}
	out := make(map[int]struct{}, len(launches))
	for pid := range launches {
		out[pid] = struct{}{}
	}
	return out, nil
}

// SessionLaunches is SessionMembers with the launch each process descends from.
func SessionLaunches(session string) (map[int]ID, error) {
	out := map[int]ID{}
	if !supported || session == "" {
		return out, nil
	}
	if err := scanAll(); err != nil {
		return nil, err
	}
	candidates := registered()
	for _, l := range candidates {
		if l.session != session {
			continue
		}
		l.mu.Lock()
		if !l.released {
			for _, member := range l.members {
				out[member] = l.id
			}
		}
		l.mu.Unlock()
	}
	return out, nil
}

// registered lists every lineage still resolvable, the live ones first.
func registered() []*Lineage {
	registry.mu.Lock()
	defer registry.mu.Unlock()
	return append(slices.Collect(maps.Values(registry.live)), registry.retired...)
}

// holderOf answers from member sets young enough to trust. An older set can name
// a pid the kernel has since handed to an unrelated process.
func holderOf(pid int) (*Lineage, bool) {
	candidates := registered()
	// A live owner answers before a retired one for a shared descendant.
	for _, l := range candidates {
		l.mu.Lock()
		members, released, fresh := l.members, l.released, time.Since(l.scanned) < memberTTL
		l.mu.Unlock()
		if released || !fresh {
			continue
		}
		for _, member := range members {
			if member == pid {
				return l, true
			}
		}
	}
	return nil, false
}

// PeerResolver attributes a loopback connection to one of the given lineage
// pipe handles when local /proc inspection cannot cross a protected launch
// user-namespace boundary. Implementations must fail closed (ok == false)
// whenever the peer cannot be positively verified to hold both the loopback
// client socket and a writable end of one of the requested handles.
type PeerResolver func(local, remote netip.AddrPort, handles []uint64) (pid int, handle uint64, ok bool)

var (
	peerResolverMu sync.RWMutex
	peerResolver   PeerResolver
)

// OfPeer returns the lineage owning the process on the far end of a loopback
// connection, given the listener's own address and the client address.
func OfPeer(local, remote netip.AddrPort) (*Lineage, bool) {
	if !supported {
		return nil, false
	}
	if pid, ok := peerPID(local, remote); ok {
		if l, found := Of(pid); found {
			return l, true
		}
	}
	return resolvePeerExternally(local, remote)
}

func resolvePeerExternally(local, remote netip.AddrPort) (*Lineage, bool) {
	peerResolverMu.RLock()
	resolver := peerResolver
	peerResolverMu.RUnlock()
	if resolver == nil {
		return nil, false
	}
	candidates := registered()

	handles := make([]uint64, 0, len(candidates))
	byHandle := make(map[uint64]*Lineage, len(candidates))
	for _, l := range candidates {
		l.mu.Lock()
		released := l.released
		l.mu.Unlock()
		if released || l.peer == 0 {
			continue
		}
		if _, seen := byHandle[l.peer]; seen {
			continue
		}
		byHandle[l.peer] = l
		handles = append(handles, l.peer)
	}
	if len(handles) == 0 {
		return nil, false
	}
	pid, handle, ok := resolver(local, remote, handles)
	if !ok || pid <= 0 || handle == 0 {
		return nil, false
	}
	l, exists := byHandle[handle]
	if !exists {
		return nil, false
	}
	l.mu.Lock()
	released := l.released
	l.mu.Unlock()
	if released {
		return nil, false
	}
	return l, true
}

// Supported reports whether this platform can observe descendants. A platform
// that cannot must not offer mediated egress, because it cannot attribute one.
func Supported() bool { return supported }

func newID() ID {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// A lineage without a distinct identity cannot attribute anything.
		panic("lineage identity: " + err.Error())
	}
	return ID(hex.EncodeToString(b))
}
