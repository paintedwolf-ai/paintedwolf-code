package pythondocuments

import (
	"strings"
	"testing"
)

func TestKahnTopoSortRejectsUnorderableCycle(t *testing.T) {
	nodes := []*planGraphNode{
		{id: 0, seq: 1, relPath: "a"},
		{id: 1, seq: 2, relPath: "b"},
	}
	adj := [][]int{{1}, {0}}
	inDeg := []int{1, 1}

	ordered, err := kahnTopoSort(nodes, adj, inDeg)
	if err == nil {
		t.Fatalf("expected cycle error from kahnTopoSort, got ordered=%+v", ordered)
	}
	if !strings.Contains(err.Error(), "cyclic dependency") {
		t.Fatalf("unexpected error: %v", err)
	}
}
