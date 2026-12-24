package query

import (
	"runtime"
	"unsafe"
	"weak"

	"github.com/mikefarah/yq/v4/pkg/yqlib"
)

const (
	yqNodeBytes   = int64(unsafe.Sizeof(yqlib.CandidateNode{})) + 32 // with its slots in lists
	yqMemoryStep  = 256 << 10
	yqCollectStep = 16 << 20
)

// yqMemory accounts for what a yq expression holds. The library copies nodes
// freely and drops most of them, so when the account reaches its next mark the
// nodes that are still in use are counted anew.
type yqMemory struct {
	working  *queryWorking
	nodes    []weak.Pointer[yqlib.CandidateNode]
	used     int64
	nextMark int64
	refused  error
}

// yqRefused unwinds an evaluation whose next node was refused.
type yqRefused struct{}

// run evaluates with the account in force. The library has one hook for all
// evaluations; yqEvaluation is held here.
func (m *yqMemory) run(evaluate func() error) (err error) {
	m.nextMark = yqCollectStep
	yqlib.Reserve = m.reserve
	defer func() {
		yqlib.Reserve = nil
		m.working.Close()
		if cause := recover(); cause != nil {
			if _, ok := cause.(yqRefused); !ok {
				panic(cause)
			}
		}
		if m.refused != nil {
			err = m.refused
		}
	}()
	return evaluate()
}

func (m *yqMemory) reserve(node *yqlib.CandidateNode, text int) {
	bytes := int64(text)
	if node != nil {
		bytes += yqNodeBytes
		m.nodes = append(m.nodes, weak.Make(node))
	}
	m.used += bytes
	if m.used <= m.working.bytes {
		return
	}
	if m.used > m.nextMark {
		m.recount(bytes)
	}
	err := m.working.resize(m.used + yqMemoryStep)
	if err != nil {
		m.recount(bytes)
		err = m.working.resize(m.used)
	}
	if err != nil {
		m.refused = err
		panic(yqRefused{})
	}
}

// recount keeps the nodes a collection leaves, and what is being added.
func (m *yqMemory) recount(adding int64) {
	runtime.GC()
	texts := map[*byte]struct{}{}
	kept := m.nodes[:0]
	m.used = adding
	for _, pointer := range m.nodes {
		node := pointer.Value()
		if node == nil {
			continue
		}
		kept = append(kept, pointer)
		m.used += yqNodeBytes
		if node.Value == "" {
			continue
		}
		start := unsafe.StringData(node.Value)
		if _, shared := texts[start]; !shared {
			texts[start] = struct{}{}
			m.used += int64(len(node.Value))
		}
	}
	m.nodes = kept
	m.nextMark = m.used + max(m.used, yqCollectStep)
}

// yqInput reads the input outside the account: its size is the input's, not
// the expression's.
type yqInput struct{ yqlib.Decoder }

func (d yqInput) Decode() (*yqlib.CandidateNode, error) {
	reserve := yqlib.Reserve
	yqlib.Reserve = nil
	defer func() { yqlib.Reserve = reserve }()
	return d.Decoder.Decode()
}
