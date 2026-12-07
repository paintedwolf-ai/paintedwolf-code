package exec

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/descriptors"
)

type ownerLease struct {
	*descriptors.Lease
	owner string
}

var owners = struct {
	sync.Mutex
	active, seen map[string]int
	total, peak  int
}{active: make(map[string]int), seen: make(map[string]int)}

func (l *ownerLease) Release() {
	if l.owner != "" {
		owners.Lock()
		owners.active[l.owner]--
		if owners.active[l.owner] == 0 {
			delete(owners.active, l.owner)
		}
		owners.total--
		owners.Unlock()
	}
	l.Lease.Release()
}

func traceChildLease(l *descriptors.Lease) *ownerLease {
	w := &ownerLease{Lease: l}
	if os.Getenv("PW_REHEARSAL_CHILD_OWNERS") != "1" {
		return w
	}
	var pcs [28]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs[:])])
	var chain []string
	for {
		f, more := frames.Next()
		if symbol, ok := strings.CutPrefix(f.Function, "github.com/lycaon/lycaon/"); ok {
			chain = append(chain, symbol)
		}
		if !more {
			break
		}
	}
	w.owner = strings.Join(chain, " > ")
	if w.owner == "" {
		w.owner = "other"
	}
	owners.Lock()
	defer owners.Unlock()
	owners.active[w.owner]++
	owners.total++
	owners.seen[w.owner]++
	if owners.total > owners.peak || owners.seen[w.owner] == 1 {
		owners.peak = max(owners.peak, owners.total)
		v, _ := json.Marshal(map[string]any{"at": time.Now().UTC(), "peak": owners.peak, "concurrent": owners.total, "owners": owners.active, "new_owner": owners.seen[w.owner] == 1})
		fmt.Fprintln(os.Stderr, "PW_REHEARSAL_CHILD_OWNERS "+string(v))
	}
	return w
}

// A pipeline group has simultaneous pipes, stream copies, inherited inputs
// and supervisor endpoints. Sequenced groups never overlap.
func pipelineLease(stages []Stage) (*ownerLease, error) {
	largest := 1
	for _, g := range GroupStages(stages) {
		largest = max(largest, g.Len())
	}
	lease, ok := descriptors.Process().TryAcquire(descriptors.Child, 8+16*largest)
	if !ok {
		return nil, descriptors.ErrCapacity
	}
	return traceChildLease(lease), nil
}
