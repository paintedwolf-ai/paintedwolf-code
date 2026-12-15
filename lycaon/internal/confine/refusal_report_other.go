//go:build !linux

package confine

import (
	"os"
	"os/exec"
)

func resetHelperReportFDs() {}

func setHelperRefusalFD(int) {}

func setHelperSettleFD(int) {}

// supervisedRefusalReports is false where the kernel's own stream, when there
// is one, carries refusals.
func supervisedRefusalReports() bool { return false }

// refusalReport has no pipe where the kernel's own stream carries refusals.
func refusalReport(Confinement) (*os.File, func()) { return nil, func() {} }

type settlementPipe struct{}

func openSettlePipe(Confinement) (*os.File, *settlementPipe) { return nil, nil }

func bindSettlePipe(*exec.Cmd, *settlementPipe) func() { return func() {} }

// SettledProcesses returns 0 on platforms that settle launches outside the
// confinement helper.
func SettledProcesses(*exec.Cmd) int { return 0 }
