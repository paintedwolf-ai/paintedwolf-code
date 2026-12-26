package interp

import "strings"

// Budget meters an embedding host's work and allocation ceilings. Step is
// called before each backward jump, for-in iteration and user function call,
// which bounds every unbounded execution path; Allocate is called before a
// program builds a new string or array element of n bytes. A non-nil error
// stops execution and is returned by Execute.
type Budget interface {
	Step() error
	Allocate(n int) error
	Retain(n int) error
}

func (p *interp) step() error {
	if p.budget == nil {
		return nil
	}
	return p.budget.Step()
}

func (p *interp) allocate(n int) error {
	if p.budget == nil {
		return nil
	}
	return p.budget.Allocate(n)
}

// refusal carries a budget error out of a place that returns no error.
// executeAll recovers it and ends the program with its cause.
type refusal struct{ cause error }

func (p *interp) mustAllocate(n int) {
	if err := p.allocate(n); err != nil {
		panic(refusal{err})
	}
}

// assignElement charges a new element's key and value before storing it. In an
// element that exists, a record takes the place of the value before, so only
// growth is charged; any other string was charged when it was made.
func (p *interp) assignElement(array map[string]value, key string, v value) error {
	n := len(key)
	if old, exists := array[key]; !exists {
		n += elementOverhead + len(v.s) + len(v.backing)
	} else if growth := v.uncharged() - old.uncharged(); growth > 0 {
		n += growth
	}
	if err := p.allocate(n); err != nil {
		return err
	}
	array[strings.Clone(key)] = v
	return nil
}

func (p *interp) arrayGet(array map[string]value, key string) (value, error) {
	v, exists := array[key]
	if !exists {
		if err := p.assignElement(array, key, v); err != nil {
			return value{}, err
		}
	}
	return v, nil
}

// growFields adds empty fields until there are n, charging their storage
// first: NF = n and $n = value name a number of fields, not their content.
func (p *interp) growFields(n int, trueStr bool) error {
	if n > cap(p.fields) || n > cap(p.fieldsIsTrueStr) {
		capacity := 2 * len(p.fields)
		if capacity < n {
			capacity = n
		}
		if err := p.allocate(capacity * fieldBytes); err != nil {
			return err
		}
		p.fields = append(make([]string, 0, capacity), p.fields...)
		p.fieldsIsTrueStr = append(make([]bool, 0, capacity), p.fieldsIsTrueStr...)
	}
	for i := len(p.fields); i < n; i++ {
		p.fields = append(p.fields, "")
		p.fieldsIsTrueStr = append(p.fieldsIsTrueStr, trueStr)
	}
	return nil
}

// fieldBytes is one field's string header and its string flag.
const fieldBytes = 17

// chargeHeldRecords runs before a new record is made or read. It charges the
// records that globals and the stack still hold: locals, arguments and
// operands of every active call. A slot holds one value at a time, so only
// growth past the largest it has held is charged. An array element charges a
// record when it is stored.
func (p *interp) chargeHeldRecords() error {
	if p.budget == nil {
		return nil
	}
	n := 0
	if slots := len(p.globals) + p.sp; slots > len(p.heldBytes) {
		n += 8 * (2*slots - len(p.heldBytes))
		grown := make([]int, 2*slots)
		copy(grown, p.heldBytes)
		p.heldBytes = grown
	}
	hold := func(held []int, values []value) {
		for i, v := range values {
			if size := v.uncharged(); size > held[i] {
				n += size - held[i]
				held[i] = size
			}
		}
	}
	hold(p.heldBytes, p.globals)
	hold(p.heldBytes[len(p.globals):], p.stack[:p.sp])
	if n == 0 {
		return nil
	}
	return p.allocate(n)
}

// allocateLine charges a record rebuilt from its fields. The record before is
// charged by whatever still holds it, so only growth past the longest rebuilt
// one is charged here.
func (p *interp) allocateLine(n int) error {
	if err := p.chargeHeldRecords(); err != nil {
		return err
	}
	if n <= p.lineBytes {
		return nil
	}
	if err := p.allocate(n - p.lineBytes); err != nil {
		return err
	}
	p.lineBytes = n
	return nil
}

// elementOverhead covers one map entry and value header beyond its bytes.
const elementOverhead = 192

// formatBound is an upper bound on the bytes fmt.Sprintf produces for a
// parsed format: its literal bytes, every width and precision (including *
// arguments) and each argument's own size.
func formatBound(format string, args []any) int {
	bound, arg := 0, 0
	argSize := func() int {
		if arg >= len(args) {
			return 0
		}
		switch v := args[arg].(type) {
		case string:
			return len(v)
		case []byte:
			return len(v)
		}
		return 32
	}
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			bound++
			continue
		}
		i++
		number := 0
		for i < len(format) && strings.IndexByte(" .-+*#0123456789", format[i]) >= 0 {
			switch c := format[i]; {
			case c >= '0' && c <= '9':
				number = number*10 + int(c-'0')
				if number > 1<<30 {
					number = 1 << 30
				}
			case c == '*':
				if arg < len(args) {
					if width, ok := args[arg].(int64); ok && width > 0 {
						if width > 1<<30 {
							width = 1 << 30
						}
						bound += int(width)
					}
				}
				arg++
			default:
				bound += number
				number = 0
			}
			i++
		}
		bound += number
		if i < len(format) && format[i] == '%' {
			bound++
			continue
		}
		bound += argSize()
		arg++
	}
	return bound
}
