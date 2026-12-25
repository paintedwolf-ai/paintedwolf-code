package textutil

import (
	"errors"
	"io"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/tools"
)

// xargsBatcher retains only the current argv, not the complete input plan.
type xargsBatcher struct {
	inv                 *invocation
	plan                xargsPlan
	input               *xargsInput
	command, items      commandprogram.Fields
	at, lines           int
	size                int64
	pending             *xargsItem
	lineHasItems, ended bool
	batches             int64
	budget              commandprogram.BatchBudget
}

func newXargsBatcher(input *xargsInput, plan xargsPlan) (*xargsBatcher, error) {
	inv := input.inv
	budget := commandprogram.NewBatchBudget(inv.ports.Memory, inv.request.Invocation.Scope.Directory, inv.limit("argv_bytes"), inv.limit("expanded_fields"), int64(plan.parallel))
	if err := inv.reserve(2*budget.ArgumentBytes + 128*budget.Fields); err != nil {
		return nil, err
	}
	command := inv.operands()
	if len(command) == 0 {
		command = commandprogram.Fields{{Value: "echo", Span: inv.request.Invocation.Span}}
	}
	b := &xargsBatcher{inv: inv, plan: plan, input: input, command: command, at: len(command), budget: budget}
	if plan.join != "" {
		for i, word := range command[1:] {
			if word.Value == plan.join {
				b.at = i + 1
				break
			}
		}
	}
	b.size = b.commandBytes()
	// With -I the command is a template, and only what it becomes has a size.
	if !plan.replacing {
		if err := b.overflow(b.size, b.words()); err != nil {
			return nil, err
		}
	}
	return b, nil
}

func (b *xargsBatcher) next() (commandprogram.Fields, error) {
	for !b.ended {
		item, err := b.nextItem()
		if errors.Is(err, io.EOF) {
			b.ended = true
			if len(b.items) > 0 || b.batches == 0 && !b.plan.replacing && !b.inv.flag("-r") {
				return b.flush()
			}
			return nil, io.EOF
		}
		if err != nil {
			return nil, err
		}
		if item.present {
			if strings.IndexByte(item.value, 0) >= 0 {
				return nil, b.inv.usage(b.inv.commandWord(), "items without NUL bytes, or -0, which ends an item at each")
			}
			if b.plan.replacing {
				argv, err := b.plan.replaced(b.inv, b.command, item.value)
				if err != nil {
					return nil, err
				}
				return b.accept(argv)
			}
			next := int64(len(item.value))
			if err := b.overflow(b.size+next, b.words()+1); err != nil {
				if len(b.items) == 0 || b.plan.exact {
					return nil, err
				}
				b.pending = &item
				return b.flush()
			}
			b.items = append(b.items, commandprogram.Field{Value: item.value, Span: b.inv.request.Invocation.Span})
			b.size += next
			b.lineHasItems = true
		}
		if item.lineEnd && b.lineHasItems {
			b.lines++
			b.lineHasItems = false
		}
		if (b.plan.count > 0 && len(b.items) >= b.plan.count) || (b.plan.lines > 0 && b.lines >= b.plan.lines) {
			return b.flush()
		}
	}
	return nil, io.EOF
}

func (b *xargsBatcher) nextItem() (xargsItem, error) {
	if b.pending != nil {
		item := *b.pending
		b.pending = nil
		return item, nil
	}
	return b.input.next()
}

func (b *xargsBatcher) flush() (commandprogram.Fields, error) {
	argv := append(append(commandprogram.Fields{}, b.command[:b.at]...), b.items...)
	if b.at < len(b.command) {
		argv = append(argv, b.command[b.at+1:]...)
	}
	b.items, b.size, b.lines = nil, b.commandBytes(), 0
	return b.accept(argv)
}

func (b *xargsBatcher) accept(argv commandprogram.Fields) (commandprogram.Fields, error) {
	size := int64(0)
	for _, word := range argv {
		size += int64(len(word.Value))
	}
	if err := b.overflow(size, int64(len(argv))); err != nil {
		return nil, err
	}
	b.batches++
	if maximum := b.inv.limit("child_executions"); b.batches > maximum {
		return nil, tools.CommandLimitExceeded("child_executions", maximum, b.batches)
	}
	return argv, nil
}

// overflow refuses a command line beyond the host's limits or -s, which counts
// a terminator after every word.
func (b *xargsBatcher) overflow(size, words int64) error {
	if !b.budget.Fits(size, words) {
		return b.budget.Refusal(size, words)
	}
	if maximum := b.plan.maxChars; maximum > 0 && size+words > maximum {
		return tools.CommandLimitExceeded("argv_bytes", maximum, size+words)
	}
	return nil
}

// words counts the words of the batch so far, without -J's argument.
func (b *xargsBatcher) words() int64 {
	words := len(b.command) + len(b.items)
	if b.at < len(b.command) {
		words--
	}
	return int64(words)
}

func (b *xargsBatcher) commandBytes() int64 {
	var size int64
	for i, word := range b.command {
		if i != b.at {
			size += int64(len(word.Value))
		}
	}
	return size
}
