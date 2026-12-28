// Package gnata implements the JSONata 2.x query and transformation language for Go.
//
// Quick start:
//
//	expr, err := gnata.Compile(`Account.Order.Product.Price`)
//	result, err := expr.Eval(context.Background(), data)
//
// For high-throughput streaming workloads, use StreamEvaluator which provides
// lock-free schema-keyed plan caching and batched expression evaluation.
package gnata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/recolabs/gnata/functions"
	"github.com/recolabs/gnata/internal/decimal"
	"github.com/recolabs/gnata/internal/evaluator"
	"github.com/recolabs/gnata/internal/parser"
	"github.com/tidwall/gjson"
)

// Expression is a compiled, reusable, goroutine-safe JSONata expression.
type Expression struct {
	src string
	ast *parser.Node
	// fastPath and paths cover pure-path expressions (e.g. "Account.Name").
	fastPath bool
	paths    []string
	// pathSteps holds the un-escaped field names making up paths[0], used to
	// walk the path step-by-step (auto-mapping through arrays) when the
	// single dotted-path gjson lookup below can't resolve it directly.
	pathSteps []string
	// cmpFast covers simple path-vs-literal comparisons (e.g. `a.b = "x"`).
	// Non-nil when the expression qualifies; nil otherwise.
	cmpFast *parser.ComparisonFastPath
	// funcFast covers built-in function calls on a pure path (e.g. `$exists(a.b)`).
	// Non-nil when the expression qualifies; nil otherwise.
	funcFast *parser.FuncFastPath
	boolFast *parser.BoolFastPath
	// options holds the settings passed to Compile; nil when Compile was called
	// without options (default, unlimited float64 behavior).
	options *compileOptions
	// rootKeys caches rootKeysIn, the top-level input keys the expression
	// reads, so a map input can be decoded pruned to them. A pointer, so an
	// Expression can still be copied.
	rootKeys *rootKeyCache
}

// compileOptions holds the settings configured via Option: the resource
// limits of the jsonata-js 2.2 guardrails API (stack / timeout / sequence) and
// the decimal precision.
type compileOptions struct {
	stack            int
	timeout          time.Duration
	sequence         int
	decimalPrecision int
}

// Option configures a compiled Expression: a resource guardrail (WithStack,
// WithTimeout, WithSequence) or decimal arithmetic (WithDecimalPrecision).
type Option func(*compileOptions)

// WithStack limits the maximum lambda recursion depth. Exceeding it returns
// error D1011. Without this option, gnata still enforces its built-in limit
// of 100 (error U1001) — WithStack only changes the limit and the resulting
// error code, matching jsonata-js's `stack` guardrail.
// Calls through partial applications, compositions, builtin function
// arguments, transforms and builtins passed as higher-order functions'
// callbacks have a separate fixed limit of 1,500 nested calls (U1001), which
// WithStack does not change. A call to a lambda whose body nests more than 32
// levels deep also spends one unit per 3 levels beyond from that limit, and a
// call to a transform one unit plus one per 3 levels of its clauses.
func WithStack(n int) Option {
	return func(o *compileOptions) { o.stack = n }
}

// WithTimeout limits total evaluation time. Exceeding it returns error
// D1012. Without this option, evaluation is bounded only by the ctx passed
// to Eval, matching jsonata-js's `timeout` guardrail.
//
// The deadline is checked on every function call and periodically between
// expression nodes, without a timer goroutine, so it also applies inside a
// synchronous call on single-threaded WebAssembly hosts. A single builtin or
// custom function call is not interrupted: evaluation can exceed the timeout
// by at most the duration of the call in progress.
func WithTimeout(d time.Duration) Option {
	return func(o *compileOptions) { o.timeout = d }
}

// WithSequence limits the length of sequences built during evaluation, as
// jsonata-js's `sequence` guardrail does: the range operator (..), array
// constructors, group-by, sorts, filters (including positions a filter
// repeats, a[[0,0]]), $append, $map, $filter, $each, $keys, $spread,
// $lookup, $match, wildcard (*), descendant (**), every path step and every
// tuple stream of a #/@ binding. Exceeding it returns error D2015. As in
// jsonata-js, a path step mapping over input data counts too, so a.b over
// more than n items of a exceeds it; a last step returning an array stored
// in the data, the value of its only context that yields one, is exempt.
// The gjson fast paths keep only lookups that never cross an array, and
// $keys, whose result is bounded, falls back to the full evaluator too.
// Without this option, only the built-in 10,000,000 element hard caps
// (D2014 / D3010) apply.
func WithSequence(n int) Option {
	return func(o *compileOptions) { o.sequence = n }
}

// WithDecimalPrecision enables decimal arithmetic and comparison of numbers,
// rounded half to even to digits significant digits (e.g. 78 for uint256).
// digits must be between 17 and 100; 0 leaves decimal arithmetic off, the
// default.
//
// Numbers computed in decimal are returned as json.Number; others keep their
// type, so results and the arguments of custom functions may be float64 or
// json.Number. A float64 counts as its shortest decimal form (0.1 as 0.1), so
// for input numbers to keep more digits than float64 holds, pass raw JSON to
// EvalBytes, EvalMap or a StreamEvaluator, or decode with
// json.Decoder.UseNumber for Eval.
// Magnitudes are limited to the range of float64, with the same errors.
// A build with the gnata_nodecimal tag leaves decimal arithmetic out of the
// binary, and Compile then returns an error for any digits but 0.
// Exponentiation with a fractional power is the costliest operation, about a
// millisecond at 100 digits.
func WithDecimalPrecision(digits int) Option {
	return func(o *compileOptions) { o.decimalPrecision = digits }
}

// Compile parses a JSONata expression string and returns an Expression.
// The returned Expression is goroutine-safe and should be reused across calls.
func Compile(expr string, opts ...Option) (*Expression, error) {
	ast, err := parser.ParseAndProcess(expr)
	if err != nil {
		return nil, err
	}
	fp := parser.AnalyzeFastPath(ast)
	var o *compileOptions
	if len(opts) > 0 {
		o = &compileOptions{}
		for _, opt := range opts {
			opt(o)
		}
		if !decimal.Enabled && o.decimalPrecision != 0 {
			return nil, errors.New("gnata: WithDecimalPrecision is not available in a build with the gnata_nodecimal tag")
		}
		if o.decimalPrecision != 0 && (o.decimalPrecision < decimal.MinPrecision || o.decimalPrecision > decimal.MaxPrecision) {
			return nil, fmt.Errorf("gnata: WithDecimalPrecision %d must be between %d and %d digits",
				o.decimalPrecision, decimal.MinPrecision, decimal.MaxPrecision)
		}
		if o.decimalPrecision > 0 {
			fp.DecimalSafe()
		}
		if o.sequence > 0 {
			fp.SequenceLimited()
		}
	}
	e := &Expression{
		src:       expr,
		ast:       ast,
		fastPath:  fp.IsFastPath,
		paths:     fp.GJSONPaths,
		pathSteps: fp.PathSteps,
		cmpFast:   fp.CmpFast,
		funcFast:  fp.FuncFast,
		boolFast:  fp.BoolFast,
		options:   o,
		rootKeys:  &rootKeyCache{},
	}
	return e, nil
}

// CustomFunc is a user-defined function that can be registered with gnata.
// It receives evaluated arguments and the current context value (focus).
// Numbers arrive as float64 or json.Number (always so for numbers computed
// under WithDecimalPrecision); evaluator-style helpers such as a type switch
// on both handle either. A value of the caller's data or variables that the
// expression passes on unchanged arrives as the caller gave it (see Eval).
type CustomFunc func(args []any, focus any) (any, error)

// CustomEnvironment is a reusable root environment containing standard library
// functions and caller-provided custom functions.
type CustomEnvironment struct {
	env *evaluator.Environment
}

// NewCustomEnvironment pre-builds a reusable environment for a stable set of
// custom functions. Each evaluation creates a child environment for variables.
func NewCustomEnvironment(customFuncs map[string]CustomFunc) *CustomEnvironment {
	return &CustomEnvironment{env: newEnv(customFuncs, false)}
}

// builtinEnv is a shared root environment with all standard library functions.
// Created once at init; each eval creates a thin child env for per-call bindings.
var builtinEnv *evaluator.Environment

func init() {
	builtinEnv = newEnv(nil, false)
}

// newEnv creates a root environment with all standard library functions
// and optional custom functions registered. With sharedArgs, custom functions
// receive cached, shared normalized views of decoded input objects (see
// WithReadOnlyCustomFuncArgs) instead of a fresh copy per call.
func newEnv(customFuncs map[string]CustomFunc, sharedArgs bool) *evaluator.Environment {
	env := evaluator.NewEnvironment()
	functions.RegisterAll(env, evaluator.ApplyFunction)
	for name, fn := range customFuncs {
		wrapped := wrapCustomFunc(fn, sharedArgs)
		env.Bind(name, wrapped)
	}
	return env
}

// wrapCustomFunc wraps a user-provided custom function to normalize
// internal evaluator types (OrderedMap, Null sentinel, regex) into standard
// Go types (map[string]any, nil) before the function sees them. A regex
// argument arrives as a {"pattern", "flags"} map, and returning that same map
// returns the regex; any other map of that shape is an object.
func wrapCustomFunc(fn CustomFunc, sharedArgs bool) evaluator.EnvAwareBuiltin {
	return func(args []any, focus any, env *evaluator.Environment) (any, error) {
		origins := env.GoOrigins()
		var passed evaluator.RegexMaps
		for i, a := range args {
			normalized, err := evaluator.NormalizeTree(origins.Restore(a), sharedArgs, &passed, env)
			if err != nil {
				return nil, err
			}
			args[i] = normalized
		}
		focus, err := evaluator.NormalizeTree(origins.Restore(focus), sharedArgs, &passed, env)
		if err != nil {
			return nil, err
		}
		result, err := fn(args, focus)
		if re := passed.Lookup(result); re != nil {
			return re, err
		}
		// The function's own Go values are read as Eval reads its input.
		return env.ReadGoResult(result, args, focus, sharedArgs), err
	}
}

// NormalizeValue converts internal evaluator types to standard Go types.
// OrderedMap becomes map[string]any, the null sentinel becomes nil, a regex
// becomes its {"pattern", "flags"} map, and slices are recursively normalized
// only when they contain internal types.
// Scalar values and slices of pure scalars pass through without allocation:
// maps in the result are always freshly allocated and may be modified, but
// slices may be the caller's own and must not be modified in place.
// Arrays holding no map that the input shares may come back shared, but
// every occurrence of an object gets a map of its own.
func NormalizeValue(v any) any {
	out, _ := evaluator.NormalizeTree(v, false, nil, nil)
	return out
}

func recoverEvalPanic(errp *error) { //nolint:gocritic // ptrToRefParam: must mutate caller's error via pointer
	if r := recover(); r != nil {
		switch v := r.(type) {
		case *evaluator.JSONataError:
			*errp = v
		case error:
			*errp = v
		default:
			*errp = fmt.Errorf("gnata: unexpected panic: %v", r)
		}
	}
}

// goValues marks an evaluation's data and vars as the caller's Go values
// (see Eval), and holds the conversions made of them so far, nil for none,
// which the expressions of one batch share.
type goValues struct {
	origins *evaluator.GoOrigins
}

// evalCore evaluates the expression against data and vars. With goVals nil
// they are in the evaluator's shapes, as decoded JSON is; otherwise they
// are the caller's Go values, each converted where the expression reads it
// and handed back where the result passes it through (see Eval).
func (e *Expression) evalCore(
	ctx context.Context, data any, parent *evaluator.Environment, vars map[string]any, goVals *goValues,
) (result any, err error) {
	defer recoverEvalPanic(&err)
	env := evaluator.NewChildEnvironment(parent)
	env.ResetCallCounter()
	env.SetContext(ctx)
	if goVals != nil {
		env.ReadGoValues(goVals.origins)
		switch data.(type) {
		case map[string]any, *evaluator.OrderedMap:
			// An object's fields are read as the expression reaches them.
		default:
			// Any other input is one value, read whole.
			data = env.ReadGoValue(data)
		}
	}
	if e.options != nil {
		if e.options.timeout > 0 {
			env.SetDeadline(time.Now().Add(e.options.timeout))
		}
		if e.options.stack > 0 {
			env.SetMaxStackDepth(e.options.stack)
		}
		if e.options.sequence > 0 {
			env.SetMaxSequence(e.options.sequence)
		}
		if e.options.decimalPrecision > 0 {
			env.SetDecimalPrecision(e.options.decimalPrecision)
		}
	}
	env.Bind("$", data)
	env.SetRootInput(data)
	for k, v := range vars {
		env.Bind(k, v)
	}
	result, err = evaluator.EvalResult(e.ast, data, env)
	if err != nil {
		if env.DeadlineExceeded() {
			return nil, &evaluator.JSONataError{Code: "D1012", Message: fmt.Sprintf("Evaluation timeout after %s", e.options.timeout)}
		}
		return nil, err
	}
	if seq, ok := result.(*evaluator.Sequence); ok {
		result = evaluator.CollapseSequence(seq)
	}
	if re, ok := result.(*evaluator.RegexLiteral); ok {
		return re.ToMap(), nil
	}
	result = evaluator.StripTypedArrays(result)
	// A custom function's result is converted in any evaluation.
	origins := env.GoOrigins()
	if origins == nil {
		return result, nil
	}
	if goVals != nil {
		goVals.origins = origins
	}
	return origins.Restore(result), nil
}

// evalGo is evalCore for data and vars given as Go values.
func (e *Expression) evalGo(ctx context.Context, data any, parent *evaluator.Environment, vars map[string]any) (any, error) {
	return e.evalCore(ctx, data, parent, vars, &goValues{})
}

// evalDecoded is evalCore for decoded JSON data and vars given as Go
// values.
func (e *Expression) evalDecoded(ctx context.Context, data any, parent *evaluator.Environment, vars map[string]any) (any, error) {
	if len(vars) == 0 {
		return e.evalCore(ctx, data, parent, nil, nil)
	}
	return e.evalCore(ctx, data, parent, vars, &goValues{})
}

// Eval evaluates the expression against pre-parsed Go data: map[string]any,
// []any, string, float64, json.Number, bool and nil, as encoding/json decodes
// JSON, are read as they are. Other Go values that encoding/json can encode
// are read as their JSON: typed slices and maps such as []map[string]any or
// map[string]string, integers, pointers, structs and json.Marshaler values
// such as time.Time and json.RawMessage. The result is the same as EvalBytes
// on the JSON encoding of data, and data is never modified. A value of the
// caller's that the expression passes through unchanged comes back as it
// was given, in the result and in a custom function's arguments: `tags`
// on a []string returns that []string, and `n` on an int that int, while
// values the expression computes are in the shapes above. A string or bool
// of a named type comes back as a plain string or bool. Values with no JSON
// form, such as functions and channels, pass through as they are. The same
// holds for variables given to EvalWithVars and the other *WithVars entry
// points. A value is converted where the expression reads it: one it
// doesn't read is never looked at, a path such as order.status or $v.a.b
// looks only at the fields it names, and a value an operator or function
// takes whole, as $string(order) does, is checked where it is taken, and
// again after a custom function that was passed an object, array or
// pointer, which it may have changed. The value the expression returns,
// and each value of an object it constructs at the top, is handed back
// unread, and $map and $filter pass items to a function of the item, or of
// the item and its index, unread. Input that is not an object is one value,
// read whole. A struct taken whole is encoded by encoding/json, so pass a
// handle the expression only hands to custom functions straight to them,
// as in $use($client). A custom function takes a field whose JSON is a
// string, number or bool as the caller gave it, a time.Time for one. Its
// result is read whole when the data or the variables are Go values (Eval,
// EvalWithVars and the other *WithVars entry points); EvalBytes without
// variables takes it as it is. A nil pointer, slice or map is null, except
// a nil map[string]any or []any, an empty object or array.
// Returns (nil, nil) for undefined results.
func (e *Expression) Eval(ctx context.Context, data any) (result any, err error) {
	return e.evalGo(ctx, data, builtinEnv, nil)
}

// tryFastPathBytes attempts the pure-path (including the array-crossing
// walker) and comparison gjson tiers, against either raw bytes or a
// pre-destructured map (exactly one of data / mapData should be non-nil,
// mirroring resolveGjsonPath). Neither tier can ever name a function, so
// this is safe to share across every EvalBytes*/EvalMap variant regardless
// of which vars or custom environment the caller passed — including callers
// whose custom environment shadows a builtin name. handled is false when
// neither tier could resolve the expression.
func (e *Expression) tryFastPathBytes(data json.RawMessage, mapData map[string]json.RawMessage) (result any, handled bool, err error) {
	if e.fastPath && len(e.paths) == 1 {
		if v, ok := resolvePurePath(e.paths[0], e.pathSteps, data, mapData, e.decimalPrecision() > 0); ok {
			return v, true, nil
		}
		// The walker couldn't resolve the path either — fall through to the
		// full evaluator.
	}
	if e.cmpFast != nil {
		if res, ok, evalErr := evalComparison(e.cmpFast, data, mapData); ok || evalErr != nil {
			return res, true, evalErr
		}
	}
	return nil, false, nil
}

// tryFuncFastBytes attempts the built-in-function fast path, against either
// raw bytes or a pre-destructured map. Unlike tryFastPathBytes, this
// dispatches purely on the function's source-text name (parser.FuncFastKind),
// with no reference to which environment the caller actually passed — so it
// is only safe for callers that always evaluate against the standard
// builtinEnv (EvalBytes, EvalBytesWithVars, EvalMap). A caller-supplied
// custom environment can register a function under a name that collides
// with a fast-path-eligible builtin (e.g. "sum", "exists", "contains");
// calling this tier for such a caller would silently run the builtin
// instead of the caller's override. EvalBytesWithCustomFuncs and
// EvalBytesWithCustomEnvironmentAndVars must not call this — they fall
// straight through to the full evaluator for function-fast expressions,
// which correctly consults the caller's environment.
func (e *Expression) tryFuncFastBytes(data json.RawMessage, mapData map[string]json.RawMessage) (result any, handled bool, err error) {
	if e.funcFast != nil {
		if res, ok, evalErr := evalFunc(e.funcFast, data, mapData); ok || evalErr != nil {
			return res, true, evalErr
		}
	}
	if e.boolFast != nil {
		if res, ok, evalErr := evalBool(e.boolFast, data, mapData); ok || evalErr != nil {
			return res, true, evalErr
		}
	}
	return nil, false, nil
}

// EvalBytes evaluates the expression against raw JSON bytes.
//
//   - Pure-path fast path: zero-copy GJSON extraction (e.g. "Account.Name").
//     When the path crosses one or more arrays (e.g. "Account.Order.Product.Price"),
//     a step-by-step gjson walk auto-maps through them without decoding the document.
//   - Comparison fast path: single gjson scan for path-vs-literal comparisons.
//   - Complex expressions: json.Unmarshal + full AST evaluation.
func (e *Expression) EvalBytes(ctx context.Context, data json.RawMessage) (result any, err error) {
	defer recoverEvalPanic(&err)
	if res, handled, fastErr := e.tryFastPathBytes(data, nil); handled || fastErr != nil {
		return res, fastErr
	}
	if res, handled, fastErr := e.tryFuncFastBytes(data, nil); handled || fastErr != nil {
		return res, fastErr
	}
	v, err := evaluator.DecodeInput(data)
	if err != nil {
		return nil, err
	}
	return e.evalCore(ctx, v, builtinEnv, nil, nil)
}

// EvalMap evaluates the expression against a map of field names to raw JSON values.
// This enables O(1) top-level key lookup with gjson fast paths for nested access,
// making it ideal for pre-destructured data (e.g. database columns, form fields).
// Full evaluation decodes only the keys the expression reads (see
// ReferencedPaths), or every key when it may read keys it doesn't name. A
// value under a key the expression doesn't read is never decoded, so a
// malformed one there doesn't make the call fail.
func (e *Expression) EvalMap(ctx context.Context, data map[string]json.RawMessage) (result any, err error) {
	defer recoverEvalPanic(&err)
	if res, handled, fastErr := e.tryFastPathBytes(nil, data); handled || fastErr != nil {
		return res, fastErr
	}
	if res, handled, fastErr := e.tryFuncFastBytes(nil, data); handled || fastErr != nil {
		return res, fastErr
	}
	v, err := decodeMapFor(data, []*Expression{e}, []int{0}, nil)
	if err != nil {
		return nil, err
	}
	return e.evalCore(ctx, v, builtinEnv, nil, nil)
}

// EvalBytesWithVars evaluates the expression against raw JSON bytes with extra
// variable bindings. Combines the gjson fast-path cascade from EvalBytes with
// the variable support from EvalWithVars.
func (e *Expression) EvalBytesWithVars(ctx context.Context, data json.RawMessage, vars map[string]any) (result any, err error) {
	defer recoverEvalPanic(&err)
	if res, handled, fastErr := e.tryFastPathBytes(data, nil); handled || fastErr != nil {
		return res, fastErr
	}
	if res, handled, fastErr := e.tryFuncFastBytes(data, nil); handled || fastErr != nil {
		return res, fastErr
	}
	v, err := evaluator.DecodeInput(data)
	if err != nil {
		return nil, err
	}
	return e.evalDecoded(ctx, v, builtinEnv, vars)
}

// EvalBytesWithCustomFuncs evaluates raw JSON bytes using a custom
// environment. The env parameter should be created via NewCustomEnv.
// Combines the pure-path/comparison gjson tiers from EvalBytes with the
// custom environment support from EvalWithCustomFuncs. Deliberately skips
// the function fast path (see tryFuncFastBytes): a caller-supplied
// environment can register a function under a name that shadows a
// fast-path-eligible builtin, and only the full evaluator consults env for
// function resolution.
func (e *Expression) EvalBytesWithCustomFuncs(
	ctx context.Context, data json.RawMessage, env *evaluator.Environment,
) (result any, err error) {
	defer recoverEvalPanic(&err)
	if res, handled, fastErr := e.tryFastPathBytes(data, nil); handled || fastErr != nil {
		return res, fastErr
	}
	v, err := evaluator.DecodeInput(data)
	if err != nil {
		return nil, err
	}
	return e.evalCore(ctx, v, env, nil, nil)
}

// EvalBytesWithCustomEnvironmentAndVars evaluates raw JSON bytes with a
// pre-built custom environment and per-call variable bindings. Construct the
// environment once via NewCustomEnvironment and reuse it across evaluations,
// same as EvalWithCustomEnvironmentAndVars. Combines the pure-path/comparison
// gjson tiers from EvalBytes with that decoded-input API's custom-function
// and $-variable support. Deliberately skips the function fast path — see
// EvalBytesWithCustomFuncs and tryFuncFastBytes for why.
func (e *Expression) EvalBytesWithCustomEnvironmentAndVars(
	ctx context.Context,
	data json.RawMessage,
	customEnv *CustomEnvironment,
	vars map[string]any,
) (result any, err error) {
	defer recoverEvalPanic(&err)
	if res, handled, fastErr := e.tryFastPathBytes(data, nil); handled || fastErr != nil {
		return res, fastErr
	}
	v, err := evaluator.DecodeInput(data)
	if err != nil {
		return nil, err
	}
	parent := builtinEnv
	if customEnv != nil {
		parent = customEnv.env
	}
	return e.evalDecoded(ctx, v, parent, vars)
}

// resolveGjsonPath resolves a gjson path from either raw bytes or a pre-decoded map.
// When data is available (EvalMany), it delegates to gjson.GetBytes on the full blob.
// When mapData is available (EvalMap), it does an O(1) map lookup for the top-level
// key, then uses gjson on the nested value bytes — skipping sibling keys entirely.
// Paths containing gjson special characters fall through to return an empty result,
// letting the caller fall back to full AST evaluation.
func resolveGjsonPath(data json.RawMessage, mapData map[string]json.RawMessage, path string) gjson.Result {
	if data != nil {
		return gjson.GetBytes(data, path)
	}
	if mapData == nil {
		return gjson.Result{}
	}
	if strings.ContainsAny(path, `\#*?@`) {
		return gjson.Result{}
	}
	key, rest, hasDot := strings.Cut(path, ".")
	raw, ok := mapData[key]
	if !ok {
		return gjson.Result{}
	}
	if !hasDot {
		return gjson.ParseBytes(raw)
	}
	return gjson.GetBytes(raw, rest)
}

// resolvePurePath resolves a pure-path fast path against raw bytes or a
// pre-decoded map, walking through arrays when a direct gjson lookup misses.
// ok is false when the walker cannot resolve the path. With useNumber, numbers
// are returned as json.Number.
func resolvePurePath(
	path string, steps []string, data json.RawMessage, mapData map[string]json.RawMessage, useNumber bool,
) (any, bool) {
	if res := resolveGjsonPath(data, mapData, path); res.Exists() {
		return gjsonValue(&res, useNumber), true
	}
	switch {
	case len(steps) == 0:
		// The analysis gave no walk to fall back to (see
		// parser's SequenceLimited).
		return nil, false
	case data != nil:
		return walkPureStepsBytes(steps, data, useNumber)
	case mapData != nil:
		return walkPureStepsMapBytes(steps, mapData, useNumber)
	default:
		return nil, false
	}
}

// evalComparison evaluates a pre-compiled comparison fast path against raw JSON
// bytes or a pre-decoded map. Returns (result, true, nil) on success. Returns
// (nil, false, nil) when the expression cannot safely short-circuit (e.g. the
// LHS is a JSON array that requires auto-mapping), signalling the caller to
// fall back to full evaluation.
//

func evalComparison(
	c *parser.ComparisonFastPath, data json.RawMessage, mapData map[string]json.RawMessage,
) (result any, handled bool, err error) {
	lhs := resolveGjsonPath(data, mapData, c.LHSPath)
	if lhs.Exists() {
		match, ok := matchComparison(&lhs, c)
		return match, ok, nil
	}
	// gjson couldn't resolve the path. This could be because the path is
	// truly undefined OR because an intermediate element is a JSON array
	// (gjson doesn't auto-map through arrays, but JSONata does). Walk the
	// path step-by-step so the array case still avoids a full document decode.
	if len(c.LHSPathSteps) == 0 {
		return nil, false, nil
	}
	resolved, ok := walkPureStepsResolved(c.LHSPathSteps, data, mapData)
	if !ok {
		return nil, false, nil
	}
	switch v := resolved.(type) {
	case gjson.Result:
		match, matchOK := matchComparison(&v, c)
		return match, matchOK, nil
	case []gjson.Result:
		if len(v) != 1 {
			// A resolved sequence — whether flattened to more than one element,
			// or to zero elements from a field present as an empty array — is
			// never structurally equal to a scalar literal.
			return c.Op == "!=", true, nil
		}
		match, matchOK := matchComparison(&v[0], c)
		return match, matchOK, nil
	default:
		return nil, false, nil
	}
}

// matchComparison evaluates a single resolved gjson value against a
// pre-compiled comparison literal. JSON arrays and objects are never equal
// to a primitive literal regardless of the literal's type; JSONata's
// equality operator does structural, not any-element, comparison.
// ok is false only for an unrecognized RHSKind, which never occurs today
// since the parser only ever produces the four known kinds.
func matchComparison(lhs *gjson.Result, c *parser.ComparisonFastPath) (match, ok bool) {
	if lhs.Type == gjson.JSON {
		return c.Op == "!=", true
	}
	switch c.RHSKind {
	case parser.RHSKindString:
		match = lhs.Type == gjson.String && lhs.String() == c.RHSString
	case parser.RHSKindNumber:
		// Compared as float64, as Eval and jsonata-js compare numbers, so
		// integers beyond 2^53 that round to the same float are equal.
		match = lhs.Type == gjson.Number && lhs.Float() == c.RHSNumber
	case parser.RHSKindBool:
		if c.RHSBool {
			match = lhs.Type == gjson.True
		} else {
			match = lhs.Type == gjson.False
		}
	case parser.RHSKindNull:
		match = lhs.Type == gjson.Null
	default:
		return false, false
	}
	if c.Op == "!=" {
		match = !match
	}
	return match, true
}

func (e *Expression) decimalPrecision() int {
	if e.options == nil {
		return 0
	}
	return e.options.decimalPrecision
}

// fastValue converts a pure-path result, keeping numbers as json.Number under
// decimal precision.
func (e *Expression) fastValue(r *gjson.Result) any {
	return gjsonValue(r, e.decimalPrecision() > 0)
}

// gjsonValue is gjsonValueToAny, except that with useNumber (decimal precision)
// numbers stay json.Number so they keep full precision, as in the full evaluator.
func gjsonValue(r *gjson.Result, useNumber bool) any {
	if r.Type == gjson.Number && useNumber {
		return json.Number(r.Raw)
	}
	return gjsonValueToAny(r)
}

// gjsonValueToAny converts a gjson.Result to a native Go value.
func gjsonValueToAny(r *gjson.Result) any {
	switch r.Type {
	case gjson.Null:
		return evaluator.Null
	case gjson.True:
		return true
	case gjson.False:
		return false
	case gjson.Number:
		if raw := r.Raw; isCanonicalInteger(raw) {
			return json.Number(raw)
		}
		return r.Float()
	case gjson.String:
		return r.String()
	case gjson.JSON:
		if v, err := evaluator.DecodeInput(json.RawMessage(r.Raw)); err == nil {
			return v
		}
		return nil
	}
	return nil
}

// EvalWithCustomFuncs evaluates against pre-parsed data using a custom environment.
// The env parameter should be created via NewCustomEnv.
func (e *Expression) EvalWithCustomFuncs(ctx context.Context, data any, env *evaluator.Environment) (result any, err error) {
	return e.evalGo(ctx, data, env, nil)
}

// EvalWithCustomEnvironmentAndVars evaluates with a pre-built custom
// environment and per-call variable bindings. Construct the environment once
// via NewCustomEnvironment and reuse it across calls — rebuilding the
// environment per evaluation re-registers the entire standard library and is
// significantly more expensive than the per-call variable bind below.
func (e *Expression) EvalWithCustomEnvironmentAndVars(
	ctx context.Context,
	data any,
	customEnv *CustomEnvironment,
	vars map[string]any,
) (result any, err error) {
	if customEnv == nil {
		return e.evalGo(ctx, data, builtinEnv, vars)
	}
	return e.evalGo(ctx, data, customEnv.env, vars)
}

// NewCustomEnv creates a root environment with all standard library functions
// plus the provided custom functions. The returned environment is goroutine-safe
// for concurrent reads and should be reused across evaluations.
func NewCustomEnv(customFuncs map[string]CustomFunc) *evaluator.Environment {
	return newEnv(customFuncs, false)
}

// EvalWithVars evaluates the expression with extra variable bindings.
func (e *Expression) EvalWithVars(ctx context.Context, data any, vars map[string]any) (result any, err error) {
	return e.evalGo(ctx, data, builtinEnv, vars)
}

// IsFastPath reports whether this expression uses the zero-copy GJSON pure-path fast path.
func (e *Expression) IsFastPath() bool {
	return e.fastPath
}

// IsFuncFastPath reports whether this expression uses the function fast path
// (a built-in function applied to a pure path, evaluated via gjson).
func (e *Expression) IsFuncFastPath() bool {
	return e.funcFast != nil
}

// IsBooleanFastPath reports whether this expression uses the boolean fast path
// (and / or / $not over fast-path leaves, evaluated via gjson).
func (e *Expression) IsBooleanFastPath() bool {
	return e.boolFast != nil
}

// IsComparisonFastPath reports whether this expression uses the comparison fast path
// (a pure path compared to a literal, evaluated via gjson).
func (e *Expression) IsComparisonFastPath() bool {
	return e.cmpFast != nil
}

// RequiredPaths returns the GJSON paths this expression needs, for fast-path
// expressions only. ReferencedPaths covers any expression, as raw field names.
func (e *Expression) RequiredPaths() []string {
	return e.paths
}

// ReferencedPaths returns the input fields the expression reads, for any
// expression, as raw field names from the root of the input (RequiredPaths
// instead returns GJSON-escaped paths, for fast-path expressions only). Each
// distinct path appears once, in the order first seen.
//
// A path inside a predicate, sort term, group or transform resolves against
// the step it applies to: a[b = 1].c reads [a b] and [a c], and
// items^(price).name reads [items price] and [items name]. A focus binding
// keeps the step's input, so a.b@$x.c reads [a b] and [a c]. % steps back to
// the parent: a.b.%.c reads [a b] and [a c]. $ and $$ are the current and root
// input, as is a variable bound to a path once with := as a block statement.
// A lambda body reads the input it is defined in, except a tail call, which
// reads the context of the lambda's caller.
//
// A path ends where the expression reads the whole value there rather than
// named fields of it: a wildcard, a descendant, a function given it, a step
// that isn't a field name (such as a.{"k": 1}), or a transform copying it.
// a.*.c reads [a]. A call that may fill a missing argument from its context
// reads the context, decided by the builtin's signature; any other function,
// such as a custom one, is given the context, so it reads it.
//
// complete is true when evaluating the expression against its input pruned
// to these paths gives the same result. It is false when the expression may
// also read input it doesn't name: the whole input (*, **.a, $keys($), or a
// call given the root as its context, such as $string()), a variable it
// doesn't bind or binds more than once or conditionally, a lambda parameter,
// $eval, a % above the recorded paths, or more paths than the size cap
// keeps, or a % in an expression with a focus binding. Calls are checked
// against the builtins; when the expression is evaluated with a
// CustomEnvironment that replaces a builtin, use ReferencedPathsIn. A
// variable passed at evaluation (EvalWithVars) under a builtin's name
// replaces it too and isn't accounted for, so don't pass one. This is a
// static analysis, not a security boundary.
func (e *Expression) ReferencedPaths() (paths [][]string, complete bool) {
	return parser.ReferencedPaths(e.ast, readsContextIn(builtinEnv))
}

// CalledFunctions returns the names, without the $, of the functions the
// expression calls in any branch, each once in the order first seen: $f(...),
// a partial application $f(?, ...), and a function applied with ~> ($f or
// $f(...)). Builtins are included; use IsBuiltin to tell them apart. A name
// the expression binds itself (with :=, as a lambda parameter or with @ or #)
// is left out, wherever it is bound. A function passed as a value, such as
// $f in $map(a, $f), is not a call and isn't listed. It lets a caller check,
// before evaluating, that every function the expression needs will be in
// scope: gnata resolves custom functions only at evaluation time. This is a
// static analysis, not a security boundary.
func (e *Expression) CalledFunctions() []string {
	return parser.CalledFunctions(e.ast)
}

// IsBuiltin reports whether name, without the $, is a JSONata builtin.
func IsBuiltin(name string) bool {
	_, ok := builtinEnv.Lookup(name)
	return ok
}

// ReferencedPathsIn is ReferencedPaths for evaluation with env, whose
// custom functions are given their context; a nil env is the builtins, as
// in EvalWithCustomEnvironmentAndVars. Custom functions passed some other
// way (EvalWithCustomFuncs, a stream's WithCustomFunctions) aren't known
// here, so build a CustomEnvironment with them for a sound answer.
func (e *Expression) ReferencedPathsIn(env *CustomEnvironment) (paths [][]string, complete bool) {
	if env == nil {
		return e.ReferencedPaths()
	}
	return parser.ReferencedPaths(e.ast, readsContextIn(env.env))
}

// readsContextIn reports whether a call to the function name in env may read
// its context: a builtin whose signature may inject it for arguments of
// argTypes, or any other function, which is given it.
func readsContextIn(env *evaluator.Environment) parser.ReadsContext {
	return func(name string, argTypes []byte) bool {
		fn, ok := env.Lookup(name)
		builtin, isSigned := fn.(*evaluator.SignedBuiltin)
		switch {
		case !ok || !isSigned || builtin.Name != name:
			return true
		case builtin.Signature == nil:
			return len(argTypes) == 0
		}
		symbols := make([]uint8, len(argTypes))
		for i, t := range argTypes {
			symbols[i] = evaluator.ArgSymbols(t)
		}
		return builtin.Signature.MayInject(symbols)
	}
}

// DeepEqual reports whether two JSONata values are structurally equal.
// This is the same equality used by the = and != operators.
// The null sentinel equals nil, so evaluator output compares equal to values
// decoded by encoding/json, where JSON null becomes nil.
func DeepEqual(a, b any) bool {
	return evaluator.DeepEqualNullAsNil(a, b)
}

// IsNull reports whether v is the JSONata null sentinel value.
// The evaluator distinguishes JSON null (IsNull returns true) from
// JSONata undefined (Go nil). Use this when serializing evaluator output.
func IsNull(v any) bool {
	return evaluator.IsNull(v)
}

type JSONNull = evaluator.JSONNull

var Null = evaluator.Null

type OrderedMap = evaluator.OrderedMap

// ConsArray is an array built by an array constructor used as a path step,
// as in a.[b, c]. Treat it like []any when consuming evaluation results.
type ConsArray = evaluator.ConsArray

func NewOrderedMap() *OrderedMap {
	return evaluator.NewOrderedMap()
}

func NewOrderedMapWithCapacity(n int) *OrderedMap {
	return evaluator.NewOrderedMapWithCapacity(n)
}

// DecodeJSON decodes a JSON value using OrderedMap for objects, preserving
// key insertion order. Use this instead of json.Unmarshal when key order
// matters (which is always the case for JSONata evaluation).
func DecodeJSON(b json.RawMessage) (any, error) {
	return evaluator.DecodeJSON(b)
}

// isCanonicalInteger checks if a raw JSON number string represents a
// canonical integer (no decimal point, no exponent, no leading zeros except "0").
// Returns false for "-0" (not canonical; should normalize to "0") and for
// numbers with 21+ digits (JavaScript uses scientific notation for |v| >= 1e21).
func isCanonicalInteger(s string) bool {
	if s == "" {
		return false
	}
	start := 0
	if s[0] == '-' {
		start = 1
		if len(s) == 1 {
			return false
		}
	}
	digits := len(s) - start
	if s[start] == '0' {
		if digits == 1 && start == 1 {
			return false // "-0" is not canonical
		}
		return digits == 1
	}
	if digits > 20 {
		return false // JS uses scientific notation for |v| >= 1e21
	}
	for i := start; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
