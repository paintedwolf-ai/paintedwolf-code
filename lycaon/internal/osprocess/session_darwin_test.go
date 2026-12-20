//go:build darwin

package osprocess

import (
	"slices"
	"syscall"
	"testing"
)

func TestListSessionMembersDarwinClassifiesIncompleteAndExcludedEntries(t *testing.T) {
	const (
		targetSID    = 500
		memberPID    = 501
		lateChildPID = 502
		unrelatedPID = 600
		vanishedPID  = 700
		otherUserPID = 800
	)

	t.Run("healthy unrelated, vanished, and other-user entries stay complete", func(t *testing.T) {
		ops := darwinSessionOps{
			listPIDs: func() ([]int, error) {
				return []int{0, memberPID, unrelatedPID, vanishedPID, otherUserPID}, nil
			},
			getsid: func(pid int) (int, error) {
				switch pid {
				case memberPID:
					return targetSID, nil
				case unrelatedPID:
					return 600, nil
				case vanishedPID:
					return 0, syscall.ESRCH
				case otherUserPID:
					return 0, syscall.EPERM
				default:
					return 0, syscall.ESRCH
				}
			},
			probeProcess: func(pid int) error {
				if pid == otherUserPID {
					return syscall.EPERM
				}
				return syscall.ESRCH
			},
		}

		members, status := listSessionMembersDarwin(targetSID, ops)
		if status != SessionListingComplete {
			t.Fatalf("status = %v, want SessionListingComplete", status)
		}
		if !slices.Equal(members, []int{memberPID}) {
			t.Fatalf("members = %v, want [%d]", members, memberPID)
		}
	})

	t.Run("transient getsid failure on live child marks incomplete then recovers", func(t *testing.T) {
		lateFail := true
		ops := darwinSessionOps{
			listPIDs: func() ([]int, error) {
				return []int{memberPID, lateChildPID, unrelatedPID, vanishedPID, otherUserPID}, nil
			},
			getsid: func(pid int) (int, error) {
				switch pid {
				case memberPID:
					return targetSID, nil
				case lateChildPID:
					if lateFail {
						return 0, syscall.EIO
					}
					return targetSID, nil
				case unrelatedPID:
					return 600, nil
				case vanishedPID:
					return 0, syscall.ESRCH
				case otherUserPID:
					return 0, syscall.EPERM
				default:
					return 0, syscall.ESRCH
				}
			},
			probeProcess: func(pid int) error {
				switch pid {
				case memberPID, lateChildPID, unrelatedPID:
					return nil
				case otherUserPID:
					return syscall.EPERM
				default:
					return syscall.ESRCH
				}
			},
		}

		members, status := listSessionMembersDarwin(targetSID, ops)
		if status != SessionListingIncomplete {
			t.Fatalf("pass 1 status = %v, want SessionListingIncomplete", status)
		}
		if !slices.Equal(members, []int{memberPID}) {
			t.Fatalf("pass 1 members = %v, want verified [%d]", members, memberPID)
		}

		lateFail = false
		members, status = listSessionMembersDarwin(targetSID, ops)
		if status != SessionListingComplete {
			t.Fatalf("pass 2 status = %v, want SessionListingComplete", status)
		}
		if !slices.Equal(members, []int{memberPID, lateChildPID}) {
			t.Fatalf("pass 2 members = %v, want [%d %d]", members, memberPID, lateChildPID)
		}
	})

	t.Run("failed process table sysctl reports SessionListingFailed", func(t *testing.T) {
		ops := darwinSessionOps{
			listPIDs: func() ([]int, error) { return nil, syscall.ENOMEM },
		}
		if _, status := listSessionMembersDarwin(targetSID, ops); status != SessionListingFailed {
			t.Fatalf("status = %v, want SessionListingFailed", status)
		}
	})
}
