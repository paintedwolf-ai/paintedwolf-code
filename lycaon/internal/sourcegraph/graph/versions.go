package graph

import (
	"slices"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// flowPass owns assignment and control-flow evidence for one document.
// Ambiguity witnesses expire once the pass has emitted the document's edges.
type flowPass struct {
	doc           *document
	ambiguousFlow map[int]bool
}

type choice struct {
	condition, arm int
	alternative    bool
}

// A complete if/else kill needs two exclusive arms in the same entry scope.
// A loop, exception handler or nested conditional prevents that proof.
func (pass *flowPass) versionChoice(i int) (choice, bool) {
	d := pass.doc
	var branch choice
	for prev, p := i, d.unit.nodes[i].Parent; p > 0 && p != d.enclosing[i]; prev, p = p, d.unit.nodes[p].Parent {
		switch d.unit.nodes[p].Kind {
		case "if_statement", "if_expression":
			if branch.arm != 0 || d.unit.file.Lang != "python" {
				return choice{}, true
			}
			switch d.unit.nodes[prev].Field {
			case "consequence", "alternative":
				branch = choice{p, prev, d.unit.nodes[prev].Field == "alternative"}
			default:
				return choice{}, true
			}
			alt := d.unit.field(p, "alternative")
			if alt > 0 && d.unit.nodes[alt].Kind != "else_clause" {
				return choice{}, true
			}
		case "while_statement", "for_statement", "try_statement", "switch_statement", "match_statement", "conditional_expression", "case_clause", "for_expression", "while_expression", "except_clause", "with_statement", "else_if_clause":
			return choice{}, true
		}
	}
	return branch, branch.arm != 0
}

// Walk backwards over storage versions, not spelling matches. A writer
// in an exclusive sibling never reaches this read. A full two-arm join
// consumes older versions even when no single writer dominates the read.
func (pass *flowPass) reaches(i int, name string) {
	d := pass.doc
	possible := pass.ambiguousFlow[d.enclosing[i]]
	use, _ := pass.versionChoice(i)
	for enclosing := d.enclosing[i]; ; enclosing = d.enclosing[enclosing] {
		writes := d.masks[symbol{enclosing, name}]
		end, defining := slices.BinarySearch(writes, i)
		if defining {
			return
		}
		capture := enclosing != d.enclosing[i]
		possible = possible || pass.ambiguousFlow[enclosing]
		if capture {
			// A closure may run after later assignments in its defining
			// scope. Source order alone cannot pick one captured version.
			for _, w := range writes[end:] {
				if !d.flowAdmit(i) {
					return
				}
				d.edge(w, i, relation.EdgeValue, "possible")
			}
		}
		var seen map[int]choice
		for j := end - 1; j >= 0; j-- {
			write := writes[j]
			if !d.flowAdmit(i) {
				return
			}
			if parent := d.unit.nodes[write].Parent; parent >= 0 && assignment(d.unit.nodes[parent].Kind) && d.unit.nodes[parent].End >= d.unit.nodes[i].End {
				continue
			}
			branch, conditional := pass.versionChoice(write)
			closed := false
			if branch.arm != 0 {
				if branch.condition == use.condition {
					if use.arm != branch.arm {
						continue
					}
					conditional = false
				} else {
					if seen == nil {
						seen = map[int]choice{}
					}
					if prior, ok := seen[branch.condition]; ok {
						if prior.arm == branch.arm {
							continue
						}
						closed = prior.alternative != branch.alternative
					}
					seen[branch.condition] = branch
				}
			}
			possible = possible || capture || conditional
			certainty := "proven"
			if possible {
				certainty = "possible"
			}
			d.edge(write, i, "value", certainty)
			if !conditional || closed {
				return
			}
		}
		if d.unit.file.Lang == "python" && len(writes) > 0 {
			if !capture {
				d.gap(i, "edges", "uninitialized_local")
			}
			return
		}
		if enclosing == 0 {
			break
		}
	}
}

// Python comprehensions introduce an implicit scope. Loop-carried values,
// non-local writes and early exits need a control-flow proof beyond direct
// if/else joins. Emit one witness per unsupported construct and prohibit
// unconditional version claims for reads in the affected enclosing scope.
func (pass *flowPass) versionLimits() {
	d := pass.doc
	pass.ambiguousFlow = map[int]bool{}
	for i, n := range d.unit.nodes {
		var reason string
		switch n.Kind {
		case "list_comprehension", "set_comprehension", "dictionary_comprehension", "generator_expression":
			reason = "comprehension_scope"
		case "nonlocal_statement", "global_statement", "delete_statement", "named_expression", "augmented_assignment":
			reason = "unknown_writer"
		case "while_statement", "for_statement", "try_statement", "match_statement", "with_statement", "break_statement", "continue_statement":
			reason = "control_transfer"
		case "raise_statement", "return_statement":
			if _, conditional := pass.versionChoice(i); conditional {
				reason = "control_transfer"
			}
		case "if_statement":
			if _, nested := pass.versionChoice(i); nested {
				reason = "nested_branch"
			}
			if alt := d.unit.field(i, "alternative"); alt > 0 && d.unit.nodes[alt].Kind != "else_clause" {
				reason = "branch_chain"
			}
		}
		if reason != "" {
			pass.ambiguousFlow[d.enclosing[i]] = true
			d.gap(i, "edges", reason)
		}
	}
}
