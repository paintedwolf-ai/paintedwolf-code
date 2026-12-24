package graph

import (
	"strings"

	"github.com/lycaon/lycaon/internal/recognition"
)

// unit retains the syntax necessary for lowering. It never points at a
// parser arena or a mutable editor buffer. Sibling chains end in zero.
type unit struct {
	generated   bool
	comments    []CommentSpan
	file        File
	text        string
	nodes       []Node
	first, next []int
	decls       []Declaration
	malformed   bool
	loss        *loss
	added       []AddedToken
	faulty      bool // some node or token is a fault
	gaps        []SyntaxGap
	// scratch is the parse reservation that admitted this unit.
	scratch int64
}

func compact(f File, src []byte, syn Syntax) (*unit, error) {
	n := len(syn.Nodes)
	if n == 0 {
		return nil, ErrSyntax
	}
	if len(syn.Comments) > MaxNodes-n || n > MaxNodes || len(syn.Declarations) > MaxNodes {
		return nil, ErrLimit
	}
	end := 0
	for _, c := range syn.Comments {
		if c.Start < end || c.End <= c.Start || c.End > len(src) || c.Line < 1 || c.Column < 1 {
			return nil, ErrSyntax
		}
		end = c.End
	}
	for _, span := range syn.Unread {
		if span[0] < 0 || span[1] < span[0] || span[1] > len(src) {
			return nil, ErrSyntax
		}
	}
	for _, token := range syn.Added {
		if token.Parent < 0 || token.Parent >= n || token.At < 0 || token.At > len(src) {
			return nil, ErrSyntax
		}
	}
	u := &unit{comments: syn.Comments, file: f, text: string(src), nodes: syn.Nodes, first: make([]int, n), next: make([]int, n), decls: syn.Declarations, malformed: syn.Malformed, gaps: syn.Gaps, added: syn.Added, faulty: len(syn.Added) != 0}
	for i := n - 1; i >= 0; i-- {
		v := u.nodes[i]
		u.faulty = u.faulty || v.Fault != recognition.Whole
		if v.Start < 0 || v.End > len(src) || v.Start > v.End || v.Kind == "" || v.Line < 1 || v.Column < 1 {
			return nil, ErrSyntax
		}
		if i == 0 {
			if v.Parent != -1 {
				return nil, ErrSyntax
			}
			continue
		}
		if v.Parent < 0 || v.Parent >= i {
			return nil, ErrSyntax
		}
		parent := u.nodes[v.Parent]
		if v.Start < parent.Start || v.End > parent.End {
			return nil, ErrSyntax
		}
		u.next[i] = u.first[v.Parent]
		u.first[v.Parent] = i
	}
	u.readLoss(syn.Unread)
	u.generated = f.Generated || u.hasGeneratorDirective()
	return u, nil
}

// RetainedBytes charges detached syntax only. Source data, navigation facts
// and any host index are separate reservations.
func (s Syntax) RetainedBytes() int64 {
	n := int64(512 + cap(s.Comments)*32 + cap(s.Nodes)*80 + cap(s.Declarations)*48 + cap(s.Gaps)*32 + cap(s.Added)*16 + cap(s.Unread)*16)
	for _, d := range s.Declarations {
		n += int64(len(d.Kind) + len(d.Name))
	}
	return n
}

func (u *unit) bytes() int64 {
	s := Syntax{Comments: u.comments, Nodes: u.nodes, Declarations: u.decls, Added: u.added}
	return s.RetainedBytes() + int64(len(u.file.Path)+len(u.text)+len(u.first)*16) + u.loss.bytes()
}

func (u *unit) raw(i int) string {
	if i < 0 {
		return ""
	}
	n := u.nodes[i]
	return u.text[n.Start:n.End]
}

func (u *unit) field(i int, keys ...string) int {
	for _, key := range keys {
		for j := u.first[i]; j != 0; j = u.next[j] {
			if u.nodes[j].Field == key {
				return j
			}
		}
	}
	return -1
}

func (u *unit) children(i int) []int {
	var list []int
	for j := u.first[i]; j != 0; j = u.next[j] {
		list = append(list, j)
	}
	return list
}

func (u *unit) name(i int) string {
	text := u.raw(i)
	if len(text) > 1024 {
		return ""
	}
	return strings.Trim(text, " `'\"\t\n")
}
