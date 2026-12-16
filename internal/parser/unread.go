package parser

// maxUnreadSteps is the number of steps of a path UnreadSteps covers. The
// steps of a longer path past it are read whole, which costs time alone.
const maxUnreadSteps = 64

// markUnreadSteps records, on every path of the expression, which of its
// steps name values that nothing but the next step reads (see
// UnreadSteps). It depends on the expression alone, so it is decided here
// once, not by every evaluation of every step. It runs once on the whole
// expression.
func markUnreadSteps(n *Node) {
	if n == nil {
		return
	}
	if n.Type == NodePath {
		if mask := unreadSteps(n.Steps()); mask != 0 {
			n.ext.unread = mask
		}
		if plainNames(n) {
			n.flags |= flagPlainNames
		}
	}
	for _, list := range [...][]*Node{n.Steps(), n.Expressions(), n.LHS(), n.Arguments()} {
		for _, child := range list {
			markUnreadSteps(child)
		}
	}
	for _, child := range [...]*Node{
		n.Body(), n.Procedure(), n.Left, n.Right, n.Expression(), n.Condition(), n.Then(), n.Else(),
		n.Pattern(), n.Update(), n.Delete(),
	} {
		markUnreadSteps(child)
	}
	for _, term := range n.Terms() {
		markUnreadSteps(term.Expression)
	}
	if group := n.Group(); group != nil {
		for _, pair := range group.Pairs {
			markUnreadSteps(pair[0])
			markUnreadSteps(pair[1])
		}
	}
}

// UnreadSteps returns, for a path, a bit per step that names values of the
// input an evaluator need not read at every depth. Bit i is set for a step
// before the last when the step names values (a field or a wildcard, or a
// leading variable, with or without predicates) or is a leading function
// call, and the next step reads
// what it needs of them for itself: a field, with or without predicates,
// a wildcard, a search (**) or a block. For the last step it is set when the step names values
// and is not the only one, so that a caller who reads the path's result no
// further can leave them unread too.
func (n *Node) UnreadSteps() uint64 {
	if n.ext == nil {
		return 0
	}
	return n.ext.unread
}

func unreadSteps(steps []*Node) uint64 {
	var mask uint64
	for i, step := range steps {
		if i >= maxUnreadSteps {
			break
		}
		if !namesValue(step, i) && !callsFirst(step, i, len(steps)) {
			continue
		}
		if i == len(steps)-1 {
			if i > 0 {
				mask |= 1 << i
			}
			continue
		}
		next := steps[i+1]
		if next.Group() != nil {
			continue
		}
		// A subscripted field reads its base as the field alone does, a
		// search reads every value it visits, and the expressions of a
		// block read what they use of their context, as a predicate's do.
		switch base := subscriptBase(next); {
		case next.Type == NodeName, next.Type == NodeWildcard, next.Type == NodeDescendant, base != nil && base.Type == NodeName,
			next.Type == NodeBlock && !next.TupleResult():
			mask |= 1 << i
		}
	}
	return mask
}

// namesValue reports whether step i of a path is a field or a leading
// variable, with or without predicates, or a wildcard: a step whose values
// are the caller's.
func namesValue(step *Node, i int) bool {
	if step.Group() != nil {
		return false
	}
	if step.Type == NodeWildcard {
		return true
	}
	base := subscriptBase(step)
	return base != nil && (base.Type == NodeName || i == 0 && base.Type == NodeVariable)
}

// callsFirst reports whether step i of a path of n steps is a function
// call that starts it, as in $filter(a, f).b: a call that returns items of
// an argument may leave them for the next step to read.
func callsFirst(step *Node, i, n int) bool {
	return i == 0 && n > 1 && step.Type == NodeFunction && step.Group() == nil
}

// subscriptBase returns the node a chain of subscripts, node itself when it
// is none, applies to, or nil when that has a group-by.
func subscriptBase(node *Node) *Node {
	for node != nil && node.Type == NodeBinary && node.Value == "[" {
		node = node.Left
	}
	if node == nil || node.Group() != nil {
		return nil
	}
	return node
}

// PlainNames reports whether n is a path of two or more plain field names,
// as a.b.c is: no step has a predicate, a [], a binding or a group, and
// neither has the path. Over nested objects such a path is one field
// lookup per step, which an evaluator can run without its step machinery.
func (n *Node) PlainNames() bool { return n.flags&flagPlainNames != 0 }

func plainNames(path *Node) bool {
	steps := path.Steps()
	if len(steps) < 2 || path.flags != 0 || path.ext.rare != nil {
		return false
	}
	for _, step := range steps {
		// A first step is marked as starting at the root input, which only
		// matters to an array.
		if step.Type != NodeName || step.ext != nil || step.flags&^flagRootContext != 0 {
			return false
		}
	}
	return true
}
