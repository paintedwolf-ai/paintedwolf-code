package confine

import (
	"context"
	"io"
	"os"
	"os/exec"
	"strconv"

	"github.com/lycaon/lycaon/internal/sandboxmark"
)

// CommandWithLaunchMark adds the host's private process attribution mark.
func CommandWithLaunchMark(ctx context.Context, self, name string, args []string, c Confinement, mark sandboxmark.Launch) (*exec.Cmd, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, func() {}, err
	}
	if IsHelperInvocation(os.Args) {
		return nil, func() {}, ErrNestedHelper
	}
	extra := c.Process.arguments()
	var profile string
	var err error
	registeredMark := false
	defer func() {
		if registeredMark {
			sandboxmark.UnregisterLaunch(mark)
		}
	}()
	if !c.HostExecution {
		c, err = validateProfileInputs(c)
		if err != nil {
			return nil, func() {}, err
		}
		var releaseCredential func()
		c, releaseCredential, err = prepareCredentialSocket(c)
		if err != nil {
			return nil, func() {}, err
		}
		defer releaseCredential()
		if err := c.prepareControlPlaneEntries(); err != nil {
			return nil, func() {}, err
		}
		var launchPaths sbplPathRuleWriter
		launchPaths.prefix = "L"
		launchRule := sandboxMarkerRule(mark.Path(), &launchPaths)
		profile, err = renderProfile(c, sbplProfile{Source: launchRule, Params: launchPaths.params})
		if err != nil {
			return nil, func() {}, err
		}
		if mark.Path() != "" && c.sessionSocketOwner.projectID != "" && c.sessionSocketOwner.chatID != "" {
			sandboxmark.RegisterLaunch(sandboxmark.Owner{
				ProjectID: c.sessionSocketOwner.projectID,
				ChatID:    c.sessionSocketOwner.chatID,
			}, mark)
			registeredMark = true
		}
		if err := ctx.Err(); err != nil {
			return nil, func() {}, err
		}
	}
	socketFiles, closeSockets, err := socketCommandFiles(c)
	if err != nil {
		return nil, func() {}, err
	}
	// An inherited pipe keeps the profile outside writable pathnames.
	pr, pw, err := os.Pipe()
	if err != nil {
		closeSockets()
		return nil, func() {}, err
	}
	helperArgs := append([]string{helperFlag, profileFDFlag, strconv.Itoa(helperProfileFD)}, extra...)
	if c.HostExecution {
		helperArgs = append(helperArgs, pinHostExecutionFlag)
	}
	// ExtraFiles[0] lands on helperProfileFD in the child.
	files := []*os.File{pr}
	marker, err := c.lineage.SpawnFile()
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		closeSockets()
		return nil, func() {}, err
	}
	if marker != nil {
		helperArgs = append(helperArgs, lineageFDFlag, strconv.Itoa(helperLineageFD))
		files = append(files, marker)
	}
	reports, closeReports := refusalReport(c)
	if reports != nil {
		// A nil entry leaves the marker's descriptor closed when there is none.
		for len(files) < helperRefusalFD-helperProfileFD {
			files = append(files, nil)
		}
		files = append(files, reports)
		helperArgs = append(helperArgs, refusalFDFlag, strconv.Itoa(helperRefusalFD))
	}
	settleFile, settlePipe := openSettlePipe(c)
	if settleFile != nil {
		for len(files) < helperSettleFD-helperProfileFD {
			files = append(files, nil)
		}
		files = append(files, settleFile)
		helperArgs = append(helperArgs, settleFDFlag, strconv.Itoa(helperSettleFD))
	}
	files, err = appendSocketCommandFiles(files, socketFiles)
	if err != nil {
		if marker != nil {
			_ = marker.Close()
		}
		_ = pr.Close()
		_ = pw.Close()
		closeReports()
		if settlePipe != nil {
			bindSettlePipe(nil, settlePipe)()
		}
		closeSockets()
		return nil, func() {}, err
	}
	helperArgs = append(append(helperArgs, "--", name), args...)
	cmd := exec.CommandContext(ctx, self, helperArgs...)
	cmd.ExtraFiles = files
	closeSettle := bindSettlePipe(cmd, settlePipe)
	go func() {
		defer func() { _ = pw.Close() }()
		_, _ = io.WriteString(pw, profile)
	}()
	// Releasing this launch's duplicate leaves the action lease holding the live
	// lineage until ActionLease.Close retires it.
	cleanup := func() {
		closeSockets()
		_ = pr.Close()
		closeReports()
		closeSettle()
		if marker != nil {
			_ = marker.Close()
		}
	}
	registeredMark = false
	return cmd, cleanup, nil
}

// sandboxMarkerRule admits only an individual read-only ownership marker.
func sandboxMarkerRule(path string, paths *sbplPathRuleWriter) string {
	if path == "" {
		return ""
	}
	return "(allow file-write-data " + paths.pathRule(sbplLiteral, path) + ")\n"
}
