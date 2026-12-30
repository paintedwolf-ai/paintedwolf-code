package projectpaths

import (
	"fmt"
	"syscall"
	"testing"
)

func TestPermissionUtilityMessageKeepsEpermEaccesErofsDistinct(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"eperm", fmt.Errorf("open: %w", syscall.EPERM), UtilityMessage(syscall.EPERM)},
		{"eacces", fmt.Errorf("open: %w", syscall.EACCES), UtilityMessage(syscall.EACCES)},
		{"erofs", fmt.Errorf("mkdir: %w", syscall.EROFS), UtilityMessage(syscall.EROFS)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := PermissionUtilityMessage(tc.err)
			if !ok || got != tc.want {
				t.Fatalf("PermissionUtilityMessage(%v) = (%q, %v), want (%q, true)", tc.err, got, ok, tc.want)
			}
		})
	}
	if UtilityMessage(syscall.EPERM) == UtilityMessage(syscall.EACCES) {
		t.Fatalf("expected EPERM (%q) and EACCES (%q) to have distinct messages", UtilityMessage(syscall.EPERM), UtilityMessage(syscall.EACCES))
	}
}
