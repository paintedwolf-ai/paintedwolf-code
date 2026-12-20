//go:build linux

package osprocess

import (
	"fmt"
	"os"
	"slices"
	"syscall"
	"testing"
)

func fakeLinuxStat(pid, sid int) []byte {
	return []byte(fmt.Sprintf("%d (sleep) S 1 %d %d 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 12345 0 0", pid, sid, sid))
}

func TestListSessionMembersLinuxClassifiesIncompleteAndExcludedEntries(t *testing.T) {
	const (
		targetSID    = 500
		memberPID    = 501
		lateChildPID = 502
		unrelatedPID = 600
		vanishedPID  = 700
		otherUserPID = 800
		corruptPID   = 900
	)

	t.Run("healthy unrelated, vanished, and other-user entries stay complete", func(t *testing.T) {
		readStat := func(pid int) ([]byte, error) {
			switch pid {
			case memberPID:
				return fakeLinuxStat(memberPID, targetSID), nil
			case unrelatedPID:
				return fakeLinuxStat(unrelatedPID, 600), nil
			case vanishedPID:
				return nil, os.ErrNotExist
			case otherUserPID:
				return nil, os.ErrPermission
			default:
				return nil, os.ErrNotExist
			}
		}
		ops := sessionScanOps{
			listPIDs:  func() ([]int, error) { return []int{memberPID, unrelatedPID, vanishedPID, otherUserPID}, nil },
			sessionOf: func(pid int) (int, error) { return linuxSessionOf(readStat, pid) },
			probeProcess: func(pid int) error {
				if pid == otherUserPID {
					return syscall.EPERM
				}
				return syscall.ESRCH
			},
		}

		members, status := listSessionMembersWithOps(targetSID, ops)
		if status != SessionListingComplete {
			t.Fatalf("status = %v, want SessionListingComplete", status)
		}
		if !slices.Equal(members, []int{memberPID}) {
			t.Fatalf("members = %v, want [%d]", members, memberPID)
		}
	})

	t.Run("transient stat read error on live child marks incomplete then recovers", func(t *testing.T) {
		lateFail := true
		readStat := func(pid int) ([]byte, error) {
			switch pid {
			case memberPID:
				return fakeLinuxStat(memberPID, targetSID), nil
			case lateChildPID:
				if lateFail {
					return nil, syscall.EIO
				}
				return fakeLinuxStat(lateChildPID, targetSID), nil
			case unrelatedPID:
				return fakeLinuxStat(unrelatedPID, 600), nil
			case vanishedPID:
				return nil, syscall.ESRCH
			case otherUserPID:
				return nil, syscall.EACCES
			default:
				return nil, os.ErrNotExist
			}
		}
		ops := sessionScanOps{
			listPIDs: func() ([]int, error) {
				return []int{memberPID, lateChildPID, unrelatedPID, vanishedPID, otherUserPID}, nil
			},
			sessionOf: func(pid int) (int, error) { return linuxSessionOf(readStat, pid) },
			probeProcess: func(pid int) error {
				switch pid {
				case lateChildPID, memberPID, unrelatedPID:
					return nil
				case otherUserPID:
					return syscall.EPERM
				default:
					return syscall.ESRCH
				}
			},
		}

		members, status := listSessionMembersWithOps(targetSID, ops)
		if status != SessionListingIncomplete {
			t.Fatalf("pass 1 status = %v, want SessionListingIncomplete", status)
		}
		if !slices.Equal(members, []int{memberPID}) {
			t.Fatalf("pass 1 members = %v, want verified [%d]", members, memberPID)
		}

		lateFail = false
		members, status = listSessionMembersWithOps(targetSID, ops)
		if status != SessionListingComplete {
			t.Fatalf("pass 2 status = %v, want SessionListingComplete", status)
		}
		if !slices.Equal(members, []int{memberPID, lateChildPID}) {
			t.Fatalf("pass 2 members = %v, want [%d %d]", members, memberPID, lateChildPID)
		}
	})

	t.Run("unparseable stat on live process marks incomplete while vanished unparseable is ignored", func(t *testing.T) {
		corruptAlive := true
		readStat := func(pid int) ([]byte, error) {
			if pid == memberPID {
				return fakeLinuxStat(memberPID, targetSID), nil
			}
			return []byte("corrupt"), nil
		}
		ops := sessionScanOps{
			listPIDs:  func() ([]int, error) { return []int{memberPID, corruptPID}, nil },
			sessionOf: func(pid int) (int, error) { return linuxSessionOf(readStat, pid) },
			probeProcess: func(pid int) error {
				if pid == corruptPID && !corruptAlive {
					return syscall.ESRCH
				}
				return nil
			},
		}

		members, status := listSessionMembersWithOps(targetSID, ops)
		if status != SessionListingIncomplete {
			t.Fatalf("live corrupt stat status = %v, want SessionListingIncomplete", status)
		}
		if !slices.Equal(members, []int{memberPID}) {
			t.Fatalf("members = %v, want [%d]", members, memberPID)
		}

		corruptAlive = false
		_, status = listSessionMembersWithOps(targetSID, ops)
		if status != SessionListingComplete {
			t.Fatalf("vanished corrupt stat status = %v, want SessionListingComplete", status)
		}
	})
}
