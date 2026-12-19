package parser

// CalledFunctions returns the names of the functions an expression calls and
// doesn't bind itself, each once, in the order first seen. See gnata's
// Expression.CalledFunctions for the semantics.
func CalledFunctions(ast *Node) []string {
	bound, _ := boundVariables(ast)
	var names []string
	seen := map[string]bool{}
	add := func(proc *Node) {
		if proc == nil || proc.Type != NodeVariable || bound[proc.Value] || seen[proc.Value] {
			return
		}
		seen[proc.Value] = true
		names = append(names, proc.Value)
	}
	// applied is the right side of a ~>: a function, or functions composed
	// with ~>, each of which is called.
	var applied func(n *Node)
	applied = func(n *Node) {
		if n != nil && n.Type == NodeBinary && n.Value == "~>" {
			applied(n.Left)
			applied(n.Right)
			return
		}
		add(n)
	}
	var walk func(n *Node)
	walk = func(n *Node) {
		if n == nil {
			return
		}
		//nolint:exhaustive // only calls name a function
		switch n.Type {
		case NodeFunction, NodePartial:
			add(n.Procedure())
		case NodeBinary:
			if n.Value == "~>" {
				applied(n.Right)
			}
		}
		for _, child := range childNodes(n) {
			walk(child)
		}
	}
	walk(ast)
	return names
}
