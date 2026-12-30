package command

import (
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func commandExecDeniedReject(path string) error {
	path = strings.TrimSpace(path)
	data := map[string]any{}
	if path != "" {
		data["path"] = path
	}
	return &toolrejection.ToolReject{Code: policycode.CommandExecDenied, Data: data}
}

func rejectStartCommandExecDenied(err error) error {
	var denied *confine.ExecDeniedError
	if !errors.As(err, &denied) {
		return nil
	}
	return commandExecDeniedReject(denied.Path)
}
