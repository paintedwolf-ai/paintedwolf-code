package promptrender

import (
	"errors"
	"runtime"
	"slices"
	"testing"
	"testing/synctest"
)

func TestOrderedSweeps(t *testing.T) {
	for _, fail := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			workers := runtime.GOMAXPROCS(0)
			jobs := make([]int, 2*workers+1)
			for i := range jobs {
				jobs[i] = i
			}
			started := make(chan int, len(jobs))
			first := make(chan struct{})
			others := make(chan struct{})
			last := make(chan struct{})
			fault := errors.New("first failed sweep")
			run := func(i int) (int, error) {
				started <- i
				if i == 0 {
					<-first
				} else {
					<-others
				}
				if i == len(jobs)-1 {
					<-last
				}
				if fail && i == 1 {
					return i, fault
				}
				if fail && i > 1 {
					return i, errors.New("later failure")
				}
				return i, nil
			}
			var got []int
			var err error
			go func() {
				err = runOrderedSweeps(jobs, run, func(i int) { got = append(got, i) })
			}()
			synctest.Wait()
			if len(started) != workers {
				t.Errorf("started %d sweeps with %d workers", len(started), workers)
			}
			close(others)
			synctest.Wait()
			if !fail && workers > 1 && len(started) != len(jobs) {
				t.Errorf("idle workers left %d sweeps behind the first", len(jobs)-len(started))
			}
			close(first)
			synctest.Wait()
			if !fail && !slices.Equal(got, jobs[:len(jobs)-1]) {
				t.Errorf("merged prefix %v before the last sweep finished", got)
			}
			close(last)
			synctest.Wait()
			want := jobs
			var wantErr error
			if fail {
				want, wantErr = jobs[:1], fault
			}
			if !slices.Equal(got, want) || !errors.Is(err, wantErr) {
				t.Errorf("merged %v, error %v, want %v, %v", got, err, want, wantErr)
			}
		})
	}
}
