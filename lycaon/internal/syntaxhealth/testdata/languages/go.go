package orders

import (
	"errors"
	"fmt"
)

type Point struct{ X, Y int }
type Store[T any] struct {
	rows  []T
	names map[string][]int
}

func (s *Store[T]) Walk(limit int, keep func(T) bool) (n int, err error) {
	a, b := 0, 1
	c := a + b
	for i, row := range s.rows {
		if keep(row) && a != b &&
			(a < limit || b > 4) {
			for a < 10 && b > 0 {
				a += 2
				b--
			}
		} else if v, ok := s.names["a"]; ok && len(v) > i {
			continue
		} else {
			break
		}
	}
	switch {
	case a > 3:
		c = a<<2 | b
	default:
		c = -a
	}
	switch v := any(c).(type) {
	case int, int64:
		fmt.Println(v)
	case nil:
		return
	}
	defer func() {
		if r := recover(); r != nil {
			err = errors.New("no")
		}
	}()
	select {
	case <-make(chan int):
	default:
	}
	if p := (Point{X: 1, Y: 2}); p.X == a {
		return p.Y, nil
	}
	return c, fmt.Errorf("walk %d: %w", c, errors.New(`raw`))
}
