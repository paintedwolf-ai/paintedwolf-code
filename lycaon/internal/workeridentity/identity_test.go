package workeridentity

import "testing"

func TestWorkspaceIdentityAcrossRounds(t *testing.T) {
	key := WorkspaceKey("project", "record", "first")
	if WorkspaceKey(" project ", " record ", "next") != key {
		t.Fatal("rebinding changed the worker's workspace key")
	}
	for _, other := range []string{
		WorkspaceKey("other", "record", "first"),
		WorkspaceKey("project", "", "first"),
	} {
		if other == key {
			t.Fatal("an unrelated workspace shared the same key")
		}
	}
	if WorkspaceKey("project", "", "first") == WorkspaceKey("project", "", "next") {
		t.Fatal("distinct jobs without a worker record shared a workspace")
	}
	for _, tc := range []struct{ name, agent, key, want string }{
		{" alpha ", "reviewer", key, "alpha"},
		{" ", " reviewer ", key, "reviewer"},
		{"", "", key, "worker-" + key[:8]},
		{"", "", "", "worker"},
	} {
		if got := DisplayLabel(tc.name, tc.agent, tc.key); got != tc.want {
			t.Errorf("DisplayLabel(%q, %q, %q) = %q, want %q", tc.name, tc.agent, tc.key, got, tc.want)
		}
	}
}
