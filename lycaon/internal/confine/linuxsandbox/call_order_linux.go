//go:build linux

package linuxsandbox

import (
	"runtime"
	"sync"

	"golang.org/x/sys/unix"
)

// callOrder runs calls beside each other, but one thread's in the order they
// were made: a thread that a signal interrupts makes its call again.
type callOrder struct {
	// start runs a job on another goroutine.
	start func(job func())
	mu    sync.Mutex
	// waiting holds, for each thread with a call under way, those behind it.
	waiting map[int][]func()
}

func newCallOrder(start func(func())) *callOrder {
	return &callOrder{start: start, waiting: map[int][]func(){}}
}

func (o *callOrder) run(thread int, job func()) {
	o.mu.Lock()
	behind, busy := o.waiting[thread]
	if busy {
		o.waiting[thread] = append(behind, job)
		o.mu.Unlock()
		return
	}
	o.waiting[thread] = nil
	o.mu.Unlock()
	o.start(func() {
		for job != nil {
			job()
			job = o.next(thread)
		}
	})
}

func (o *callOrder) next(thread int) func() {
	o.mu.Lock()
	defer o.mu.Unlock()
	behind := o.waiting[thread]
	if len(behind) == 0 {
		delete(o.waiting, thread)
		return nil
	}
	o.waiting[thread] = behind[1:]
	return behind[0]
}

// callThreads run the performer's calls, so that one waiting for a slow disk
// holds up no other. Each has an umask and a working directory of its own and
// no capability.
type callThreads struct {
	idle  chan func()
	spare chan struct{}
	all   sync.WaitGroup
	// unfit is called in place of a job on a thread that could not be set up.
	unfit func()
}

func newCallThreads(unfit func()) *callThreads {
	return &callThreads{idle: make(chan func()), spare: make(chan struct{}, runtime.GOMAXPROCS(0)), unfit: unfit}
}

func (c *callThreads) start(job func()) {
	select {
	case c.idle <- job:
	default:
		c.all.Add(1)
		go c.serve(job)
	}
}

func (c *callThreads) serve(job func()) {
	defer c.all.Done()
	// The thread ends with this goroutine.
	runtime.LockOSThread()
	if unix.Unshare(unix.CLONE_FS) != nil || clearCapabilities() != nil {
		c.unfit()
		return
	}
	for {
		job()
		select {
		case c.spare <- struct{}{}:
		default:
			return
		}
		next, open := <-c.idle
		<-c.spare
		if !open {
			return
		}
		job = next
	}
}

func (c *callThreads) close() {
	close(c.idle)
	c.all.Wait()
}
