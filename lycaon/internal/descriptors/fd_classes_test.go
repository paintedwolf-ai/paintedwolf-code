package descriptors

import (
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestClassifyFDTargetBoundedAndPrivacySafe(t *testing.T) {
	cases := []struct {
		target string
		want   FDClass
	}{
		{"/home/alice/.ssh/id_rsa", FDClassFile},
		{"/tmp/secret-token-12345/store.db-wal", FDClassFile},
		{"/dev/null", FDClassFile},
		{"socket:[987654]", FDClassSocket},
		{"pipe:[123456]", FDClassPipe},
		{"anon_inode:[eventpoll]", FDClassAnonInodeEventpoll},
		{"anon_inode:[pidfd]", FDClassAnonInodePidfd},
		{"anon_inode:inotify", FDClassAnonInodeInotify},
		{"anon_inode:[inotify]", FDClassAnonInodeInotify},
		{"anon_inode:[eventfd]", FDClassAnonInodeOther},
		{"anon_inode:[timerfd]", FDClassAnonInodeOther},
		{"127.0.0.1:8080->127.0.0.1:54321", FDClassOther},
		{"", FDClassOther},
		{"unexpected-secret-value", FDClassOther},
	}

	allowed := make(map[string]bool)
	for _, name := range FDClassNames() {
		allowed[name] = true
	}
	if len(allowed) != int(fdClassCount) {
		t.Fatalf("FDClassNames length = %d, want %d", len(allowed), fdClassCount)
	}

	for _, tc := range cases {
		got := ClassifyFDTarget(tc.target)
		if got != tc.want {
			t.Errorf("ClassifyFDTarget(%q) = %v (%s), want %v (%s)", tc.target, got, got.String(), tc.want, tc.want.String())
		}
		label := got.String()
		if !allowed[label] {
			t.Errorf("ClassifyFDTarget(%q) produced unbounded label %q", tc.target, label)
		}
		for _, forbidden := range []string{"alice", "id_rsa", "secret", "store.db", "127.0.0.1", "987654", "/"} {
			if strings.Contains(label, forbidden) {
				t.Errorf("class label %q leaked forbidden token %q", label, forbidden)
			}
		}
	}
}

func TestPerformanceSnapshotSamplesFreshFDsWithoutChangingAdmissionCensus(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux /proc/self/fd classification only")
	}
	now := time.Now()
	controller := newController(func() Observation { return Observation{Count: 1, Available: true, limit: policyCeiling} }, func() time.Time { return now })
	before := controller.Snapshot()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatalf("create descriptor census fixture pipe: %v", err)
	}
	defer read.Close()
	defer write.Close()
	observed, classes, admission := controller.PerformanceSnapshot()
	if admission != before {
		t.Fatalf("returned admission census = %+v, want %+v", admission, before)
	}
	total := 0
	for _, count := range classes {
		total += count
	}
	if !observed.Sampled || observed.Measured != total || classes[FDClassPipe] < 2 || observed.Measured <= before.Measured {
		t.Fatalf("fresh census = %+v, classes = %v, before = %+v", observed, classes, before)
	}
	if after := controller.Snapshot(); after != before {
		t.Fatalf("performance capture changed admission: before = %+v, after = %+v", before, after)
	}
}
