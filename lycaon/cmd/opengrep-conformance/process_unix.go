//go:build darwin || linux

package main

import (
	"errors"
	"os"
	"os/exec"
	"syscall"

	hostexec "github.com/lycaon/lycaon/internal/exec"
)

type evaluationProcess struct {
	cmd   *exec.Cmd
	group *hostexec.ProcessGroup
}

func newEvaluationProcess(cmd *exec.Cmd) (*evaluationProcess, error) {
	return &evaluationProcess{cmd: cmd}, nil
}

func (p *evaluationProcess) start() (err error) {
	p.group, err = hostexec.StartHostGroup(p.cmd)
	return err
}

// wait returns once the scanner and every worker it left have ended.
func (p *evaluationProcess) wait() error { return p.group.Wait() }

func (p *evaluationProcess) close() {
	if p.group != nil {
		p.group.Stop()
		_ = p.group.Wait()
	}
}

func (p *evaluationProcess) sample() (processMemorySample, error) {
	return processGroupMemory(p.cmd.Process.Pid)
}

func vanishedProcess(err error) bool { return os.IsNotExist(err) || errors.Is(err, syscall.ESRCH) }
