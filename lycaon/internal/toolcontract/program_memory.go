package toolcontract

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
)

// ProgramMemoryLimits sizes one program's aggregate admission accounts.
// Working covers parser scratch, predicate/pattern work and stream codec
// scratch; State covers retained source, plans, snapshots and projections.
type ProgramMemoryLimits struct {
	Working int64
	State   int64
}

// Program memory accounts a catalog limit declares it bounds.
const (
	MemoryAccountWorking      = "working"
	MemoryAccountState        = "state"
	MemoryAccountSessionState = "session_output_state"
	MemoryAccountSessionSpill = "session_spill"
)

// MemoryAccountLimits returns the catalog limit declared for each memory account.
func MemoryAccountLimits(limits []ResourceLimit) map[string]ResourceLimit {
	out := map[string]ResourceLimit{}
	for _, limit := range limits {
		if limit.MemoryAccount != "" {
			out[limit.MemoryAccount] = limit
		}
	}
	return out
}

// MemoryAccountLimitID is the catalog limit declared for a memory account,
// the limit a refusal on that account names.
func MemoryAccountLimitID(account string) string {
	return memoryAccountLimitIDs()[account]
}

// memoryAccountLimitIDs is read once so a refusal on a hot path allocates
// nothing to name its limit.
var memoryAccountLimitIDs = sync.OnceValue(func() map[string]string {
	ids := map[string]string{}
	catalog, err := operationLanguage()
	if err != nil {
		return ids
	}
	for account, limit := range MemoryAccountLimits(catalog.Language.Limits) {
		ids[account] = limit.ID
	}
	return ids
})

// CatalogProgramMemoryLimits derives the accounts from the frozen catalog's
// declared working and state limits.
func CatalogProgramMemoryLimits() (ProgramMemoryLimits, error) {
	catalog, err := operationLanguage()
	if err != nil {
		return ProgramMemoryLimits{}, err
	}
	accounts := MemoryAccountLimits(catalog.Language.Limits)
	working, state := accounts[MemoryAccountWorking], accounts[MemoryAccountState]
	limits := ProgramMemoryLimits{Working: working.Maximum, State: state.Maximum}
	if limits.Working < 1 || limits.State < 1 {
		return limits, fmt.Errorf("compiled language is missing program memory bounds")
	}
	return limits, nil
}

// ProgramMemoryLimitError is a typed refusal naming the catalog limit it
// reached; admission never waits for this program's own leases to be released.
type ProgramMemoryLimitError struct {
	LimitID           string
	Maximum, Observed int64
	Held, Requested   int64
	Phase             MemoryPhase
}

func (e *ProgramMemoryLimitError) Error() string {
	return fmt.Sprintf("program memory limit %s exceeded: %d > %d", e.LimitID, e.Observed, e.Maximum)
}

// ProgramMemory is the one aggregate memory admission shared by a program's
// parser, snapshots, predicates, streams and native dispatch. It is logical
// capacity accounting, not a heap or RSS limit, and grants no authority.
type ProgramMemory struct {
	mu           sync.Mutex
	limits       ProgramMemoryLimits
	working      int64
	state        int64
	peak         ProgramMemoryUsage
	reservations int64
}

// ProgramMemoryUsage reports currently held (or peak) bytes per account.
type ProgramMemoryUsage struct {
	Working int64
	State   int64
}

func NewProgramMemory(limits ProgramMemoryLimits) (*ProgramMemory, error) {
	if limits.Working < 1 || limits.State < 1 {
		return nil, fmt.Errorf("program memory requires positive working and state limits")
	}
	return &ProgramMemory{limits: limits}, nil
}

// Reserve admits working storage; release returns it exactly once.
func (m *ProgramMemory) Reserve(ctx context.Context, n int64) (func(), error) {
	return m.reserve(ctx, n, false)
}

// ReserveProgramState admits retained state; release returns it exactly once.
func (m *ProgramMemory) ReserveProgramState(ctx context.Context, n int64) (func(), error) {
	return m.reserve(ctx, n, true)
}

// ReserveBytes admits secret-screening working bytes, which the detector
// returns by count with ReleaseBytes rather than through a lease.
func (m *ProgramMemory) ReserveBytes(ctx context.Context, n int64) error {
	_, err := m.reserve(ctx, n, false)
	return err
}

// ReleaseBytes returns working bytes admitted by ReserveBytes.
func (m *ProgramMemory) ReleaseBytes(n int64) {
	if m == nil || n <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.working = max(m.working-n, 0)
}

// InUse reports currently held bytes.
func (m *ProgramMemory) InUse() ProgramMemoryUsage {
	if m == nil {
		return ProgramMemoryUsage{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return ProgramMemoryUsage{Working: m.working, State: m.state}
}

// AvailableWorking reports capacity not held by current working leases.
func (m *ProgramMemory) AvailableWorking() int64 {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return max(m.limits.Working-m.working, 0)
}

// Reservations counts admitted reservations, including released ones.
func (m *ProgramMemory) Reservations() int64 {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reservations
}

// Peak reports the highest concurrently held bytes per account.
func (m *ProgramMemory) Peak() ProgramMemoryUsage {
	if m == nil {
		return ProgramMemoryUsage{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.peak
}

func (m *ProgramMemory) reserve(ctx context.Context, n int64, state bool) (func(), error) {
	if m == nil || ctx == nil {
		return nil, fmt.Errorf("program memory admission requires a ledger and context")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if n < 0 {
		return nil, fmt.Errorf("program memory reservation must be nonnegative")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	used, maximum, account := &m.working, m.limits.Working, MemoryAccountWorking
	if state {
		used, maximum, account = &m.state, m.limits.State, MemoryAccountState
	}
	if n > maximum-*used {
		return nil, &ProgramMemoryLimitError{LimitID: MemoryAccountLimitID(account), Maximum: maximum, Observed: *used + n, Held: *used, Requested: n, Phase: memoryPhase(ctx)}
	}
	*used += n
	m.reservations++
	m.peak.Working, m.peak.State = max(m.peak.Working, m.working), max(m.peak.State, m.state)
	var released atomic.Bool
	return func() {
		if released.CompareAndSwap(false, true) {
			m.mu.Lock()
			*used -= n
			m.mu.Unlock()
		}
	}, nil
}

// ProgramStateCapacity is an admission snapshot; reservations remain authoritative.
type ProgramStateCapacity struct{ Maximum, Held, Available int64 }

func (m *ProgramMemory) BatchStateCapacity() ProgramStateCapacity {
	m.mu.Lock()
	defer m.mu.Unlock()
	return ProgramStateCapacity{Maximum: m.limits.State, Held: m.state, Available: max(0, m.limits.State-m.state)}
}

type MemoryPhase string

const (
	ReviewEncoding   MemoryPhase = "review_encoding"
	ReviewDecoding   MemoryPhase = "review_decoding"
	InputScreening   MemoryPhase = "input_screening"
	ArgumentSnapshot MemoryPhase = "argument_snapshot"
	InputProvenance  MemoryPhase = "input_provenance"
	QueryDecoding    MemoryPhase = "query_decoding"
)

type memoryPhaseKey struct{}

// WithMemoryPhase identifies the host stage responsible for a reservation.
func WithMemoryPhase(ctx context.Context, phase MemoryPhase) context.Context {
	return context.WithValue(ctx, memoryPhaseKey{}, phase)
}

func memoryPhase(ctx context.Context) MemoryPhase {
	phase, _ := ctx.Value(memoryPhaseKey{}).(MemoryPhase)
	return phase
}

// CheckWorking admits a transient working-memory charge that is released
// immediately without allocating a release closure.
func (m *ProgramMemory) CheckWorking(ctx context.Context, n int64) error {
	if m == nil || ctx == nil {
		return fmt.Errorf("program memory admission requires a ledger and context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if n < 0 {
		return fmt.Errorf("program memory reservation must be nonnegative")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if n > m.limits.Working-m.working {
		return &ProgramMemoryLimitError{LimitID: MemoryAccountLimitID(MemoryAccountWorking), Maximum: m.limits.Working, Observed: m.working + n, Held: m.working, Requested: n, Phase: memoryPhase(ctx)}
	}
	m.reservations++
	m.peak.Working = max(m.peak.Working, m.working+n)
	return nil
}
