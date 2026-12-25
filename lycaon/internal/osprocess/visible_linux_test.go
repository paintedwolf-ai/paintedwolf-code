//go:build linux

package osprocess

import "testing"

func TestAProcThatHidesProcessesDoesNotListEveryone(t *testing.T) {
	const root = "1 0 8:1 / / rw,relatime - ext4 /dev/sda1 rw\n"
	proc := func(options string) string {
		return "23 1 0:21 / /proc rw,nosuid shared:12 - proc proc " + options + "\n"
	}
	for mounts, listed := range map[string]bool{
		root + proc("rw"):                        true,
		root + proc("rw,hidepid=0"):              true,
		root + proc("rw,hidepid=off"):            true,
		root + proc("rw,gid=4,hidepid=1"):        false,
		root + proc("rw,hidepid=2"):              false,
		root + proc("rw,hidepid=invisible"):      false,
		root + proc("rw,hidepid=ptraceable"):     false,
		root + proc("rw") + proc("hidepid=2"):    false,
		root + proc("hidepid=2") + proc("rw"):    true,
		root + "9 1 0:9 / /proc rw - tmpfs t rw": false,
		root:                                     false,
		"":                                       false,
	} {
		if err := everyoneListed(mounts); (err == nil) != listed {
			t.Errorf("the mount table\n%s\nreads as %v, want everyone listed: %t", mounts, err, listed)
		}
	}
}
