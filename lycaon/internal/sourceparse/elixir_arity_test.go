package sourceparse

import (
	"testing"
)

// Elixir names a function by its name and the number of its arguments, and an
// import lists both.
func TestElixirCallsBindByNameAndArgumentCount(t *testing.T) {
	t.Parallel()
	const provider = "defmodule B do\n  def f(), do: 1\n  def two(a, b) when a > b, do: a\n  def some(a, b \\\\ 1), do: a + b\nend\n"
	caller := func(only, call string) workspace {
		return workspace{"b.ex": provider, "m.ex": "defmodule M do\n  import B, only: [" + only + "]\n  def g(x), do: " + call + "\nend\n"}
	}
	for name, c := range map[string]struct {
		files workspace
		bound bool
	}{
		"as listed":                   {caller("f: 0", "f()"), true},
		"one more than listed":        {caller("f: 0", "f(x)"), false},
		"listed but not declared":     {caller("f: 1", "f(x)"), false},
		"guarded":                     {caller("two: 2", "two(x, 1)"), true},
		"fewer than listed":           {caller("two: 2", "two(x)"), false},
		"piped value is an argument":  {caller("two: 2", "x |> two(1)"), true},
		"piped value is one too many": {caller("f: 0", "x |> f()"), false},
		"default left out":            {caller("some: 1", "some(x)"), true},
		"default given":               {caller("some: 2", "some(x, 2)"), true},
		"below the default":           {caller("some: 0", "some()"), false},
		"block is an argument":        {caller("two: 2", "(two(x) do\n    1\n  end)"), true},
		"same file":                   {workspace{"m.ex": "defmodule M do\n  def f(), do: 1\n  def g(), do: f()\nend\n"}, true},
		"same file, other count":      {workspace{"m.ex": "defmodule M do\n  def f(), do: 1\n  def g(x), do: f(x)\nend\n"}, false},
		"same file, two of a name":    {workspace{"m.ex": "defmodule M do\n  def f(), do: 1\n  def f(x), do: x\n  def g(x), do: f(x)\nend\n"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tables := loadTables(t, c.files, "calls", "unresolved_calls").Tables
			bound := len(tables["calls"])
			if (bound == 1) != c.bound || bound > 1 || bound+len(tables["unresolved_calls"]) != 1 {
				t.Errorf("bound %d and left %d open, want bound %v\ncalls %v\nopen %v", bound, len(tables["unresolved_calls"]), c.bound, tables["calls"], tables["unresolved_calls"])
			}
		})
	}
}
