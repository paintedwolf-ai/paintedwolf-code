package descriptors

import (
	"runtime"
	"strings"
	"testing"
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

func TestObserveNativeLinuxPopulatesFDClasses(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux /proc/self/fd classification only")
	}
	obs := ObserveNative()
	if !obs.Available || obs.Count <= 0 {
		t.Fatalf("ObserveNative() = %+v, want available with count > 0", obs)
	}
	total := 0
	for _, n := range obs.ByFDClass {
		if n < 0 {
			t.Fatalf("negative FD class count in %+v", obs.ByFDClass)
		}
		total += n
	}
	if total != obs.Count {
		t.Fatalf("sum(ByFDClass) = %d, want obs.Count = %d", total, obs.Count)
	}
}
