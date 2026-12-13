package summarize

import (
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/textrank"
)

// ChildImportance holds grounded depth-tiebreak signals for one subtree child.
// Counts are machine state only — link targets and import edges.
type ChildImportance struct {
	DocLinks int
	FanIn    int
}

// SubtreeImportance maps child Path → signals. Keys are SubtreeNode.Path values
// for direct children of the ranked parent (and optionally deeper nodes).
type SubtreeImportance map[string]ChildImportance

func importanceScore(c ChildImportance) int {
	return c.DocLinks + c.FanIn
}

func childContaining(parent *SubtreeNode, targetPath string) *SubtreeNode {
	if parent == nil || targetPath == "" {
		return nil
	}
	targetPath = strings.TrimSuffix(targetPath, "/")
	for _, c := range parent.Children {
		if c == nil {
			continue
		}
		p := strings.TrimSuffix(c.Path, "/")
		if p == "" {
			continue
		}
		if targetPath == p || strings.HasPrefix(targetPath, p+"/") {
			return c
		}
	}
	return nil
}

// RepresentativeFilePath returns one source file path under n (first file leaf).
func RepresentativeFilePath(n *SubtreeNode) string {
	if n == nil {
		return ""
	}
	if n.Kind == SubtreeKindFile {
		return n.Path
	}
	if n.Representative != "" {
		return n.Representative
	}
	for _, c := range n.Children {
		if p := RepresentativeFilePath(c); p != "" {
			return p
		}
	}
	return ""
}

// rankChildrenImportance adds reference and task tie-breaks.
func rankChildrenImportance(node *SubtreeNode, imp SubtreeImportance, task string) []*SubtreeNode {
	if node == nil || len(node.Children) == 0 {
		return nil
	}
	out := append([]*SubtreeNode(nil), node.Children...)
	useImp := len(imp) > 0
	taskScores := childPathTaskScores(task, out)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		ma, mb := material(a), material(b)
		if ma != mb {
			return ma > mb
		}
		if useImp {
			ia, ib := importanceScore(imp[a.Path]), importanceScore(imp[b.Path])
			if ia != ib {
				return ia > ib
			}
		}
		if taskScores != nil {
			sa, sb := taskScores[a.Path], taskScores[b.Path]
			if sa != sb {
				return sa > sb
			}
		}
		if a.Material.Bytes != b.Material.Bytes {
			return a.Material.Bytes > b.Material.Bytes
		}
		return a.Path < b.Path
	})
	return out
}

// childPathTaskScores is IDF-weighted overlap of task terms against each
// child's Path. Empty task or <2 children → nil (no-op).
func childPathTaskScores(task string, children []*SubtreeNode) map[string]float64 {
	if len(taskQueryTerms(task)) == 0 || len(children) < 2 {
		return nil
	}
	var nodes []*SubtreeNode
	var docs [][]textrank.Field
	for _, c := range children {
		if c == nil {
			continue
		}
		nodes = append(nodes, c)
		docs = append(docs, []textrank.Field{{Text: c.Path, Weight: 1}})
	}
	if len(nodes) < 2 {
		return nil
	}
	scores := taskFieldScores(task, docs)
	out := make(map[string]float64, len(nodes))
	for i, c := range nodes {
		out[c.Path] = scores[i]
	}
	return out
}

func recordImportanceBoosts(drilled, rolled []*SubtreeNode, imp SubtreeImportance, stats *CuratorStats) {
	if stats == nil || len(imp) == 0 || len(drilled) == 0 || len(rolled) == 0 {
		return
	}
	for _, d := range drilled {
		if d == nil {
			continue
		}
		di := imp[d.Path]
		for _, r := range rolled {
			if r == nil || material(d) != material(r) {
				continue
			}
			ri := imp[r.Path]
			if di.DocLinks > ri.DocLinks {
				stats.DoclinkBoosts++
			}
			if di.FanIn > ri.FanIn {
				stats.FaninBoosts++
			}
		}
	}
}
