package persistence

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every registered project's agent policy is protected from start-up on:
// start-up fails without a first read, and a later failed read drops nothing.
func TestAgentPolicyStaysProtectedWhenProjectsCannotBeRead(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	registry := project.NewSQLRegistry(database)
	root := t.TempDir()
	_, err := projecttest.CreateWithRoot(t.Context(), registry, root)
	testutil.FailErr(t, "create project", err)
	protected := func() bool {
		_, ok := confine.AgentPolicyPath(filepath.Join(root, protectedpath.AgentsMDFileName))
		return ok
	}
	if protected() {
		t.Fatal("policy is protected before the roots are installed")
	}

	release, err := wireAgentPolicyRoots(t.Context(), registry)
	testutil.FailErr(t, "install roots", err)
	defer release()
	if !protected() {
		t.Fatal("policy of a registered project is not protected")
	}
	testutil.FailErr(t, "close store", database.Close())
	if !protected() {
		t.Fatal("a failed read dropped the protection")
	}
	if _, err := wireAgentPolicyRoots(t.Context(), registry); err == nil {
		t.Fatal("start-up accepted roots it could not read")
	}
}
