package main

import (
	"fmt"
	"os"

	"github.com/lycaon/lycaon/internal/configlayout"
)

const logsSiblingName = "pw-logs"

// runLogs delegates to the separate log viewer.
func runLogs(args []string) error {
	path, err := resolveLogsSibling()
	if err != nil {
		return err
	}
	return execLogsSibling(path, args)
}

// resolveLogsSibling finds the log viewer the release package installs beside
// the host.
func resolveLogsSibling() (string, error) {
	if path := configlayout.SiblingExecutable(logsSiblingName); path != "" {
		return path, nil
	}
	return "", fmt.Errorf("%s is not installed beside the engine; install it from the app package or run ./task logs:tui from a checkout: %w", logsSiblingName, os.ErrNotExist)
}
