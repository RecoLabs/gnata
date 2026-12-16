package functions

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"

	"github.com/recolabs/gnata/internal/decimal"
	"github.com/recolabs/gnata/internal/evaluator"
)

// ── $count ────────────────────────────────────────────────────────────────────

func fnCount(args []any, _ any) (any, error) {
	if len(args) > 1 {
		return nil, &evaluator.JSONataError{Code: "T0410", Message: "$count: takes exactly 1 argument"}
	}
	if len(args) == 0 || args[0] == nil {
		return float64(0), nil
	}
	if arr, ok := evaluator.AsArray(args[0]); ok {
		return float64(len(arr)), nil
	}
	return float64(1), nil
}

// ── $append ───────────────────────────────────────────────────────────────────

func fnAppend(args []any, _ any, env *evaluator.Environment) (any, error) {
	if len(args) < 2 {
		return nil, &evaluator.JSONataError{Code: "D3006", Message: "$append: requires 2 arguments"}
	}
	// If either argument is undefined, return the other unchanged.
	if args[0] == nil {
		return args[1], nil
	}
	if args[1] == nil {
		return args[0], nil
	}
	a := evaluator.AppendItems(args[0])
	b := evaluator.AppendItems(args[1])
	if err := env.CheckSequence(len(a) + len(b)); err != nil {
		return nil, err
	}
	const maxAppendSize = 10_000_000
	if len(a)+len(b) > maxAppendSize {
		return nil, &evaluator.JSONataError{
			Code:    "D3010",
			Message: fmt.Sprintf("$append: result array exceeds maximum size of %d elements", maxAppendSize),
		}
	}
	if out := slices.Concat(a, b); out != nil {
		return out, nil
	}
	return []any{}, nil
}

// tryAsArray returns a []any if v is an array (see evaluator.AsArray) or a *Sequence,
// or nil if v is a scalar. Used for auto-mapping: functions that expect a
// scalar can map over arrays when one is provided.
func tryAsArray(v any) []any {
	if arr, ok := evaluator.AsArray(v); ok {
		return arr
	}
	switch val := v.(type) {
	case *evaluator.Sequence:
		return evaluator.CollapseToSlice(val)
	default:
		return nil
	}
}

// ── $sort ─────────────────────────────────────────────────────────────────────

func makeFnSort(evalFn EvalFn) evaluator.EnvAwareBuiltin {
	return func(args []any, focus any, env *evaluator.Environment) (any, error) {
		var arrVal any
		var fn any
		switch len(args) {
		case 0:
			arrVal = env.ReadGoValue(focus)
		case 1:
			if evaluator.IsFunction(args[0]) {
				// arg is a function → use focus as the array
				arrVal = env.ReadGoValue(focus)
				fn = args[0]
			} else {
				arrVal = args[0]
			}
		default:
			arrVal = args[0]
			fn = args[1]
		}
		if arrVal == nil {
			return nil, nil
		}
		arr := evaluator.AppendItems(arrVal)
		if len(arr) <= 1 {
			return arr, nil
		}

		if fn == nil && len(arr) > 0 {
			allNum := true
			allStr := true
			for _, item := range arr {
				if _, ok := evaluator.ToFloat64(item); !ok {
					allNum = false
				}
				if _, ok := item.(string); !ok {
					allStr = false
				}
			}
			if !allNum && !allStr {
				return nil, &evaluator.JSONataError{
					Code:    "D3070",
					Message: "$sort: each element of the array must be of the same type - strings or numbers",
				}
			}
		}
		sorted := slices.Clone(arr)
		var cmpFn func(a, b any) (int, error)
		if fn != nil {
			// JSONata $sort comparator: fn(a, b) returns true when a should come
			// before b. We call fn(b, a) and map true→-1 (a<b), false→0 (a>=b).
			// SortItemsErr only tests < 0, so +1 is unnecessary.
			sortArgs := make([]any, 2)
			cmpFn = func(a, b any) (int, error) {
				sortArgs[0] = b
				sortArgs[1] = a
				result, err := evalFn(fn, sortArgs, env)
				if err != nil {
					return 0, err
				}
				if jsTruthy(result) {
					return -1, nil
				}
				return 0, nil
			}
		} else if prec := env.DecimalPrecision(); prec > 0 {
			cmpFn = func(a, b any) (int, error) {
				if c, ok := evaluator.DecimalCmp(a, b, prec); ok {
					return c, nil
				}
				return defaultCompare(a, b)
			}
		} else {
			cmpFn = defaultCompare
		}
		if err := evaluator.SortItemsErr(sorted, cmpFn); err != nil {
			return nil, err
		}
		return sorted, nil
	}
}

func defaultCompare(a, b any) (int, error) {
	if av, aOk := evaluator.ToFloat64(a); aOk {
		if bv, bOk := evaluator.ToFloat64(b); bOk {
			if av < bv {
				return -1, nil
			} else if av > bv {
				return 1, nil
			}
			return 0, nil
		}
	}
	if av, aOk := a.(string); aOk {
		if bv, bOk := b.(string); bOk {
			if av < bv {
				return -1, nil
			} else if av > bv {
				return 1, nil
			}
			return 0, nil
		}
	}
	return 0, fmt.Errorf("$sort: cannot compare %T and %T", a, b)
}

// ── $reverse ──────────────────────────────────────────────────────────────────

func fnReverse(args []any, _ any) (any, error) {
	if len(args) == 0 || args[0] == nil {
		return nil, nil
	}
	arr := evaluator.AppendItems(args[0])
	if len(arr) <= 1 {
		return arr, nil
	}
	result := slices.Clone(arr)
	slices.Reverse(result)
	return result, nil
}

// ── $shuffle ──────────────────────────────────────────────────────────────────

func fnShuffle(args []any, _ any) (any, error) {
	if len(args) == 0 || args[0] == nil {
		return nil, nil
	}
	arr := evaluator.AppendItems(args[0])
	if len(arr) <= 1 {
		return arr, nil
	}
	result := slices.Clone(arr)
	rand.Shuffle(len(result), func(i, j int) {
		result[i], result[j] = result[j], result[i]
	})
	return result, nil
}

// ── $distinct ─────────────────────────────────────────────────────────────────

// numberKey keys a number by its canonical decimal form, apart from strings.
type numberKey string

// fnDistinct deduplicates, comparing numbers in decimal to env's decimal
// precision, or in float64 when it is off.
func fnDistinct(args []any, _ any, env *evaluator.Environment) (any, error) {
	prec, equaler := env.DecimalPrecision(), evaluator.NewEqualer(env)
	if len(args) == 0 || args[0] == nil {
		return nil, nil
	}
	if evaluator.IsNull(args[0]) {
		return evaluator.Null, nil
	}
	arr, ok := args[0].([]any)
	if !ok {
		if seq, ok2 := args[0].(*evaluator.Sequence); ok2 {
			arr = evaluator.CollapseToSlice(seq)
		} else {
			return args[0], nil
		}
	}
	if len(arr) <= 1 {
		// No dedup needed — return as plain array. Sequence wrapping
		// (and thus singleton-unwrap) only applies when dedup actually
		// reduced a multi-element input.
		return arr, nil
	}
	result := make([]any, 0, len(arr))
	seen := make(map[any]bool, len(arr))
	var complexItems []any
	for _, v := range arr {
		if prec > 0 {
			if d, ok := decimal.FromValue(v, prec); ok {
				key := numberKey(d.String(prec))
				if !seen[key] {
					seen[key] = true
					result = append(result, v)
				}
				continue
			}
		}
		switch tv := v.(type) {
		case string, float64, bool:
			if !seen[v] {
				seen[v] = true
				result = append(result, v)
			}
		case json.Number:
			f, err := tv.Float64()
			key := any(tv.String())
			if err == nil {
				key = f
			}
			if !seen[key] {
				seen[key] = true
				result = append(result, v)
			}
		default:
			if v == nil || evaluator.IsNull(v) {
				key := fmt.Sprintf("__nil_%T", v)
				if !seen[key] {
					seen[key] = true
					result = append(result, v)
				}
				continue
			}
			found, err := holdsEqual(complexItems, v, equaler)
			if err != nil {
				return nil, err
			}
			if !found {
				complexItems = append(complexItems, v)
				result = append(result, v)
			}
		}
	}
	return &evaluator.Sequence{Values: result, ArgShaped: true}, nil
}

// holdsEqual reports whether items holds a value equal to v.
func holdsEqual(items []any, v any, equaler *evaluator.Equaler) (bool, error) {
	for _, item := range items {
		if equal, err := equaler.Equal(v, item); equal || err != nil {
			return equal, err
		}
	}
	return false, nil
}

// ── $flatten ──────────────────────────────────────────────────────────────────

func fnFlatten(args []any, _ any, env *evaluator.Environment) (any, error) {
	if len(args) == 0 || args[0] == nil {
		return nil, nil
	}
	arr := evaluator.AppendItems(args[0])

	depth := -1 // unlimited
	if len(args) >= 2 && args[1] != nil {
		df, ok := evaluator.ToFloat64(args[1])
		if !ok {
			return nil, &evaluator.JSONataError{Code: "T0410", Message: "$flatten: depth argument must be a number"}
		}
		depth = evaluator.ToIntClamped(df)
	}

	result := make([]any, 0, len(arr))
	err := evaluator.EachLeaf("flatten", arr, depth, env, func(item any) error {
		result = append(result, item)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// ── $zip ──────────────────────────────────────────────────────────────────────

func fnZip(args []any, _ any) (any, error) {
	if len(args) == 0 {
		// jsonata-js's <a+> signature needs an argument.
		return nil, &evaluator.JSONataError{Code: "T0410", Message: "argument 1 does not match function signature"}
	}
	// Determine shortest length.
	minLen := -1
	arrays := make([][]any, 0, len(args))
	for _, arg := range args {
		if arg == nil {
			arr := []any{}
			arrays = append(arrays, arr)
			if minLen < 0 || len(arr) < minLen {
				minLen = len(arr)
			}
			continue
		}
		arr := evaluator.AppendItems(arg)
		arrays = append(arrays, arr)
		if minLen < 0 || len(arr) < minLen {
			minLen = len(arr)
		}
	}
	if minLen <= 0 {
		return []any{}, nil
	}
	result := make([]any, minLen)
	for i := range minLen {
		tuple := make([]any, len(arrays))
		for j, arr := range arrays {
			if i < len(arr) {
				tuple[j] = arr[i]
			}
		}
		result[i] = tuple
	}
	return result, nil
}
