//go:build linux

package main

import (
	"os"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/launchguard"
)

func TestPWLaunchEntryRefusesInvalidAndUnsealedInvocations(t *testing.T) {
	if len(os.Environ()) != 0 {
		t.Fatalf("init did not scrub ambient environment: %v", os.Environ())
	}
	for name, args := range map[string][]string{
		"desktop without frame":      {"pw-launch-entry"},
		"broker agent without frame": {"pw-launch-entry", launchguard.BrokerAgentArgument},
		"intake without transition":  {"pw-launch-entry", launchguard.MountIntakeArgument},
		"view without transition":    {"pw-launch-entry", launchguard.MountViewArgument},
		"unknown argument":           {"pw-launch-entry", "--other"},
	} {
		t.Run(name, func(t *testing.T) {
			var stderr strings.Builder
			if code := run(args, &stderr); code != 1 || !strings.Contains(stderr.String(), "protected launch refused") {
				t.Fatalf("exit=%d stderr=%q", code, stderr.String())
			}
		})
	}
}

func TestPWLaunchEntryBwrapProbeResponder(t *testing.T) {
	for _, argv0 := range []string{"bwrap", "/opt/painted-wolf-code/libexec/glycin/bwrap"} {
		var stderr strings.Builder
		code := run([]string{argv0, "--unshare-all", "--die-with-parent", "/usr/bin/true"}, &stderr)
		if code != 1 || stderr.String() != "bwrap: No permissions to create a new namespace\n" {
			t.Fatalf("argv0=%q exit=%d stderr=%q", argv0, code, stderr.String())
		}
	}
}
