package queryengine

import (
	"runtime"
	"sync/atomic"
)

// SeqLock implements the sequence-lock protocol for memory sources (SD21 §3):
// a writer increments the counter to an odd value before mutating state and
// publishes the next even value afterwards. A reader retries while odd and
// accepts the read only if the sequence is unchanged afterwards.
type SeqLock struct {
	seq atomic.Uint64
}

// BeginWrite marks a write in progress (odd sequence). Callers must serialize
// concurrent writers with a mutex.
func (s *SeqLock) BeginWrite() uint64 {
	return s.seq.Add(1)
}

// EndWrite publishes the completed write (even sequence).
func (s *SeqLock) EndWrite() uint64 {
	return s.seq.Add(1)
}

// Current returns the current sequence value (odd means write in progress).
func (s *SeqLock) Current() uint64 {
	return s.seq.Load()
}

// BeginRead spins until no write is in progress and returns the even sequence
// captured before reading.
func (s *SeqLock) BeginRead() uint64 {
	for {
		v := s.seq.Load()
		if v&1 == 0 {
			return v
		}
		runtime.Gosched()
	}
}

// ValidateRead reports whether no write occurred since captured (and none is
// currently in progress).
func (s *SeqLock) ValidateRead(captured uint64) bool {
	if captured&1 != 0 {
		return false
	}
	return s.seq.Load() == captured
}

// ReadConsistent executes readFn under the sequence lock, retrying while a
// write overlaps, up to maxAttempts times. Returns (seq, true) on a consistent
// read, or (0, false) if contention prevented a consistent read.
func (s *SeqLock) ReadConsistent(maxAttempts int, readFn func()) (uint64, bool) {
	if maxAttempts <= 0 {
		maxAttempts = 8
	}
	for i := 0; i < maxAttempts; i++ {
		seq := s.BeginRead()
		readFn()
		if s.ValidateRead(seq) {
			return seq, true
		}
	}
	return 0, false
}
