package agent

import (
	"fmt"
	"testing"
)

// A step that prints one value ends it with a line end; the next step is given
// the value without it. Text of several lines is passed on whole.
func TestAOneLineValueIsPassedOnWithoutItsLineEnd(t *testing.T) {
	for _, c := range []struct{ result, param, want string }{
		{"2026-11-26T02:48:59Z\r\n", "${node.%s}", "2026-11-26T02:48:59Z"},
		{"ECBF9E6D\n", "${node.%s}", "ECBF9E6D"},
		{"2026-12-02T06:51:35Z\n", "since ${node.%s} on", "since 2026-12-02T06:51:35Z on"},
		{"line one\nline two\n", "${node.%s}", "line one\nline two\n"},
		{"no line end", "${node.%s}", "no line end"},
	} {
		g, dep := graphWithDep(t, c.result, StateResolved)
		n := &Node{Params: map[string]any{"x": fmt.Sprintf(c.param, dep)}}
		n.ID = g.AddNode(n)
		if err := substituteTemplates(n, g, nil); err != nil {
			t.Fatalf("%q: %v", c.result, err)
		}
		if got := n.Params["x"]; got != c.want {
			t.Errorf("%q in %q: got %q, want %q", c.result, c.param, got, c.want)
		}
	}
}
