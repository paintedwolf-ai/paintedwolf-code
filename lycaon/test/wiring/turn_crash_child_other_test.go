//go:build !unix

package wiring

import "os/exec"

func configureCrashChildProcessGroup(*exec.Cmd) {}

func signalCrashChildQuit(int) {}

func killCrashChildProcessGroup(int) {}
