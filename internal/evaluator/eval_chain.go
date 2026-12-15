package evaluator

import (
	"fmt"

	"github.com/recolabs/gnata/internal/parser"
)

// evalChain applies right to piped, whose shape (see argShape) is
// pipedShape, returning the result and its shape.
func evalChain(right *parser.Node, piped any, pipedShape argShape, input any, env *Environment) (any, argShape, error) {
	// Handle right-associative chaining: a ~> (f ~> g) → (a ~> f) ~> g
	if right.Type == parser.NodeBinary && right.Value == "~>" {
		if r1, shape, err := evalChain(right.Left, piped, pipedShape, input, env); err != nil {
			return nil, argShape{}, err
		} else if r1 == nil {
			return nil, argShape{}, nil
		} else {
			return evalChain(right.Right, r1, shape, input, env)
		}
	}
	if right.Type == parser.NodeFunction && right.Procedure() != nil {
		fn, err := Eval(right.Procedure(), input, env)
		if err != nil {
			return nil, argShape{}, err
		}
		args := append(make([]any, 0, 1+len(right.Arguments())), piped)
		for _, argNode := range right.Arguments() {
			if argNode.Type == parser.NodePlaceholder {
				args = append(args, nil)
				continue
			}
			val, err := Eval(argNode, input, env)
			if err != nil {
				return nil, argShape{}, err
			}
			args = append(args, val)
		}
		// Like a direct call, wrap the function arguments, but not the piped
		// value, which jsonata-js passes as it is.
		if reachesLambda(fn) {
			for i, arg := range args[1:] {
				args[i+1] = wrapFunctionArg(arg, env)
			}
		}
		return callShaped(fn, args, pipedShape, input, env, right.KeepArray())
	}
	// Right is a function reference or other expression.
	fn, err := Eval(right, input, env)
	if err != nil {
		return nil, argShape{}, err
	}
	if fn == nil {
		return nil, argShape{}, &JSONataError{Code: "T1006", Message: "attempted to invoke undefined function"}
	}
	if !IsFunction(fn) {
		return nil, argShape{}, &JSONataError{
			Code:    "T2006",
			Message: fmt.Sprintf("the right-hand side of the ~> operator must be a function, got %T", fn),
		}
	}
	// If piped value is itself a function, create a function composition rather
	// than calling fn(piped). e.g. $trim ~> $uppercase creates a composed function.
	// As in jsonata-js's λ($x){ $g($f($x)) }, $f gets one argument and a null
	// context, and $g, a tail call, the context of the call to the composition.
	if IsFunction(piped) {
		return &SignedBuiltin{
			Fn: func(args []any, focus any, _ *Environment) (any, error) {
				var x any
				if len(args) > 0 {
					x = args[0]
				}
				intermediate, err := callFunction(piped, []any{x}, Null, env)
				if err != nil {
					return nil, err
				}
				intermediate = CollapseAndKeep(intermediate, false)
				res, err := callFunction(fn, []any{intermediate}, focus, env)
				if err != nil {
					return nil, err
				}
				return CollapseAndKeep(res, false), nil
			},
			Arity:        1,
			CallsLambdas: isLambda(piped) && isLambda(fn),
		}, argShape{}, nil
	}
	// jsonata-js applies a bare function reference with a null context.
	return callShaped(fn, []any{piped}, pipedShape, Null, env, false)
}

func evalBlock(node *parser.Node, input any, env *Environment) (any, error) {
	return evalBlockRead(node, input, env, readWhole)
}

// evalBlockRead is evalBlock with the value of its last expression read as
// far as read says (see evalNamed). The values of the others are dropped,
// so they are read no further than their shape.
func evalBlockRead(node *parser.Node, input any, env *Environment, read argRead) (any, error) {
	exprs := node.Expressions()
	if len(exprs) == 0 {
		return settleRaw(nil, node.KeepArray()), nil
	}
	childEnv := NewChildEnvironment(env)
	last := len(exprs) - 1
	for _, expr := range exprs[:last] {
		if _, err := evalNamed(expr, input, childEnv, readShape); err != nil {
			return nil, err
		}
	}
	val, err := evalNamed(exprs[last], input, childEnv, read)
	if err != nil {
		return nil, err
	}
	return settleRaw(val, node.KeepArray()), nil
}

func evalCondition(node *parser.Node, input any, env *Environment) (any, error) {
	return evalConditionRead(node, input, env, readWhole)
}

// evalConditionRead is evalCondition with the value of the branch taken
// read as far as read says (see evalNamed).
func evalConditionRead(node *parser.Node, input any, env *Environment, read argRead) (any, error) {
	truthy, err := evalTested(node.Condition(), input, env)
	if err != nil {
		return nil, err
	}
	branch := node.Then()
	if !truthy {
		branch = node.Else()
	}
	result, err := evalNamed(branch, input, env, read)
	if err != nil {
		return nil, err
	}
	return settleRaw(result, node.KeepArray()), nil
}

// evalTested evaluates node for its boolean alone. An object is true when
// it has a field, whatever its fields hold, and an array when one of its
// items is, so the value is read no further than that takes: reading it at
// every depth would walk all of a large object or array to test that it
// is there.
func evalTested(node *parser.Node, input any, env *Environment) (bool, error) {
	val, err := evalNamed(node, input, env, readShape)
	if err != nil {
		return false, err
	}
	if !isScalar(val) && env.readsGo() {
		if truthy, ok := env.testUnread(val); ok {
			return truthy, nil
		}
		val = env.readAll(val)
	}
	return ToBooleanEnv(val, env)
}

// testUnread returns the boolean of v, a value as readTop returns it, and
// whether it could tell without reading v at every depth: an object's, or
// that of an array of scalars and objects up to its first true item.
func (e *Environment) testUnread(v any) (truthy, ok bool) {
	switch val := v.(type) {
	case map[string]any:
		return len(val) > 0, true
	case *OrderedMap:
		return val.Len() > 0, true
	case []any:
		for _, item := range val {
			switch it := e.readTop(item).(type) {
			case map[string]any:
				truthy = len(it) > 0
			case *OrderedMap:
				truthy = it.Len() > 0
			default:
				if !isScalar(it) {
					// A nested array, or one of the evaluator's own.
					return false, false
				}
				truthy = ToBoolean(it)
			}
			if truthy {
				return true, true
			}
		}
		return false, true
	}
	return false, false
}

func evalBind(node *parser.Node, input any, env *Environment) (any, error) {
	val, _, err := evalShapedBind(node, input, env, readWhole)
	return val, err
}
