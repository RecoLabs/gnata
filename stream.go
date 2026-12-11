package gnata

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/recolabs/gnata/internal/evaluator"
	"github.com/recolabs/gnata/internal/parser"
)

// StreamEvaluator manages compiled expressions for high-throughput streaming evaluation.
// It evaluates multiple expressions against each event with per-schema GroupPlan caching.
//
// Expressions are stored in an atomically swapped slice so reads in EvalMany are fully
// lock-free. Writes (Add / Compile) take a mutex and publish a new copy-on-write slice.
// Goroutine-safe for concurrent EvalMany calls and concurrent Add / Compile calls.
type StreamEvaluator struct {
	exprs     atomic.Pointer[[]*Expression] // copy-on-write; loads are lock-free
	mu        sync.Mutex                    // serialises Add / Compile writes
	cache     *BoundedCache
	metrics   MetricsHook // nil = no overhead
	customEnv *evaluator.Environment
	shadowed  map[string]struct{}
}

// MetricsHook receives evaluation telemetry from StreamEvaluator.
// Implementations must be safe for concurrent use. All methods are optional:
// a nil MetricsHook is never called.
type MetricsHook interface {
	// OnEval is called after each expression evaluation with timing and path info.
	OnEval(exprIndex int, fastPath bool, duration time.Duration, err error)
	// OnCacheHit is called when a GroupPlan is found in the schema cache.
	OnCacheHit(schemaKey string)
	// OnCacheMiss is called when a GroupPlan must be built for a schema.
	OnCacheMiss(schemaKey string)
	// OnEviction is called when a GroupPlan is evicted from the schema cache
	// due to capacity overflow.
	OnEviction()
}

// StreamOption configures a StreamEvaluator.
type StreamOption func(*streamConfig)

type streamConfig struct {
	poolSize    int
	maxSchemas  int
	metrics     MetricsHook
	customFuncs map[string]CustomFunc
	sharedArgs  bool
}

// WithPoolSize pre-warms the evaluation context pool with n entries.
func WithPoolSize(prewarm int) StreamOption {
	return func(c *streamConfig) { c.poolSize = prewarm }
}

// WithMaxCachedSchemas sets the maximum number of GroupPlans held in the
// BoundedCache (default: 10000).
func WithMaxCachedSchemas(n int) StreamOption {
	return func(c *streamConfig) { c.maxSchemas = n }
}

// WithMetricsHook attaches a MetricsHook for evaluation telemetry.
// Pass nil to disable (default). The hook must be safe for concurrent use.
func WithMetricsHook(hook MetricsHook) StreamOption {
	return func(c *streamConfig) { c.metrics = hook }
}

// WithCustomFunctions registers user-defined functions that extend the
// standard JSONata library. Functions are bound once at construction time,
// so there is zero per-evaluation overhead. The map keys are function names
// (without the leading $).
func WithCustomFunctions(fns map[string]CustomFunc) StreamOption {
	return func(c *streamConfig) { c.customFuncs = fns }
}

// WithReadOnlyCustomFuncArgs lets custom functions receive a shared, cached
// map[string]any view of objects the evaluator decoded from its input (the
// json.RawMessage / map passed to EvalMany, EvalManyWithVars, EvalOne and
// EvalMap) instead of a fresh copy on every call. This avoids re-copying the
// same payload objects when many expressions pass them to custom functions.
// The maps (and any nested maps or slices) are shared across calls and must
// not be modified. Values the caller decoded itself (e.g. with DecodeJSON and
// passed to EvalPreparsed or as variables) are never cached. Objects returned
// in results may carry the cache; do not mutate such results and pass them
// back in while this option is set.
// Without this option every call gets its own copy of each object.
func WithReadOnlyCustomFuncArgs() StreamOption {
	return func(c *streamConfig) { c.sharedArgs = true }
}

// StreamStats holds cache statistics returned by Stats().
type StreamStats struct {
	Hits      int64
	Misses    int64
	Entries   int64
	Evictions int64
}

// NewStreamEvaluator creates a streaming evaluator over the given compiled expressions.
// The initial expressions slice is copied; callers may pass nil or an empty slice and
// populate the evaluator later via Add or Compile.
func NewStreamEvaluator(expressions []*Expression, opts ...StreamOption) *StreamEvaluator {
	cfg := &streamConfig{poolSize: 0, maxSchemas: 10000}
	for _, opt := range opts {
		opt(cfg)
	}
	var customEnv *evaluator.Environment
	if len(cfg.customFuncs) > 0 {
		customEnv = newEnv(cfg.customFuncs, cfg.sharedArgs)
	}
	shadowed := make(map[string]struct{}, len(cfg.customFuncs))
	for name := range cfg.customFuncs {
		shadowed[name] = struct{}{}
	}
	se := &StreamEvaluator{
		cache:     NewBoundedCache(cfg.maxSchemas),
		metrics:   cfg.metrics,
		customEnv: customEnv,
		shadowed:  shadowed,
	}
	snap := make([]*Expression, len(expressions))
	copy(snap, expressions)
	se.exprs.Store(&snap)
	return se
}

// Add appends a pre-compiled Expression to the evaluator and returns its stable index.
//
// The index is guaranteed to be stable: once assigned it will not change even as more
// expressions are added. Pass this index to EvalMany / EvalOne.
//
// Add is safe to call concurrently with EvalMany. It invalidates the schema plan cache
// so that subsequent EvalMany calls rebuild GroupPlans with correct fast-path metadata
// for the new expression.
func (se *StreamEvaluator) Add(expr *Expression) int {
	se.mu.Lock()
	defer se.mu.Unlock()

	old := *se.exprs.Load()
	newExprs := make([]*Expression, len(old)+1)
	copy(newExprs, old)
	idx := len(old)
	newExprs[idx] = expr
	se.exprs.Store(&newExprs)

	// Invalidate cached plans so new EvalMany calls rebuild them with the
	// new expression's fast-path metadata included.
	se.cache.Invalidate()
	return idx
}

// Compile compiles a JSONata expression string, appends it to the evaluator, and
// returns its stable index. Equivalent to calling gnata.Compile followed by Add.
func (se *StreamEvaluator) Compile(src string) (int, error) {
	expr, err := Compile(src)
	if err != nil {
		return -1, err
	}
	return se.Add(expr), nil
}

// Len returns the number of compiled expressions currently registered.
func (se *StreamEvaluator) Len() int {
	return len(*se.exprs.Load())
}

// Replace swaps the expression at the given index in-place. The index must
// have been returned by a previous Add or Compile call. Replace invalidates
// the schema plan cache so that subsequent EvalMany calls rebuild GroupPlans
// with the new expression's fast-path metadata.
//
// Safe to call concurrently with EvalMany.
func (se *StreamEvaluator) Replace(idx int, expr *Expression) error {
	se.mu.Lock()
	defer se.mu.Unlock()

	old := *se.exprs.Load()
	if idx < 0 || idx >= len(old) {
		return fmt.Errorf("gnata: expression index %d out of range [0, %d)", idx, len(old))
	}
	newExprs := make([]*Expression, len(old))
	copy(newExprs, old)
	newExprs[idx] = expr
	se.exprs.Store(&newExprs)
	se.cache.Invalidate()
	return nil
}

// Remove marks the expression at the given index as removed. Removed indices
// return nil from EvalMany/EvalOne. The index is NOT reused — subsequent Add
// calls still append to the end. Remove invalidates the schema plan cache.
//
// Safe to call concurrently with EvalMany.
func (se *StreamEvaluator) Remove(idx int) error {
	se.mu.Lock()
	defer se.mu.Unlock()

	old := *se.exprs.Load()
	if idx < 0 || idx >= len(old) {
		return fmt.Errorf("gnata: expression index %d out of range [0, %d)", idx, len(old))
	}
	newExprs := make([]*Expression, len(old))
	copy(newExprs, old)
	newExprs[idx] = nil
	se.exprs.Store(&newExprs)
	se.cache.Invalidate()
	return nil
}

// Reset removes all expressions and clears the cache. After Reset, the
// evaluator is empty and new expressions can be added via Add/Compile.
// Previously assigned indices are no longer valid.
//
// Safe to call concurrently with EvalMany (in-flight evaluations use the
// old expression snapshot).
func (se *StreamEvaluator) Reset() {
	se.mu.Lock()
	defer se.mu.Unlock()

	empty := make([]*Expression, 0)
	se.exprs.Store(&empty)
	se.cache.Invalidate()
}

// EvalMany evaluates the specified expressions against raw JSON bytes.
//   - data: raw JSON bytes (not pre-parsed).
//   - schemaKey: external key identifying the event schema. On first encounter, builds
//     and caches a GroupPlan. Subsequent calls are lock-free. Pass "" to disable caching.
//   - exprIndices: which compiled expressions to evaluate.
//
// Returns results[i] = evaluation of expressions[exprIndices[i]], or nil for undefined.
func (se *StreamEvaluator) EvalMany(
	ctx context.Context, data json.RawMessage, schemaKey string, exprIndices []int,
) ([]any, error) {
	return se.evalInternal(ctx, data, nil, nil, nil, schemaKey, exprIndices)
}

// EvalManyWithVars is like EvalMany but injects extra $-variable bindings into
// the full-eval environment, read as Expression.Eval reads Go values.
// Fast-path expressions are unaffected (they never reference $-variables, so
// the fast-path result is independent of vars).
//
// Pass nil or empty vars to get exactly EvalMany behaviour at zero extra cost.
func (se *StreamEvaluator) EvalManyWithVars(
	ctx context.Context, data json.RawMessage, vars map[string]any,
	schemaKey string, exprIndices []int,
) ([]any, error) {
	return se.evalInternal(ctx, data, nil, nil, vars, schemaKey, exprIndices)
}

// EvalMap evaluates the specified expressions against a map of raw JSON values.
//   - data: map of field names to raw JSON-encoded values (decoded individually).
//     An empty map is the empty object {}; a nil map means no input, so $ is undefined.
//     Full evaluation decodes only the keys the batch's expressions read (see
//     Expression.ReferencedPaths), or every key when one may read keys it doesn't name.
//     A value under a key no expression in the batch reads is never decoded, so a
//     malformed one there doesn't make the call fail; whether one does can depend on
//     what the other expressions in the batch read.
//   - schemaKey: external key identifying the event schema. On first encounter, builds
//     and caches a GroupPlan. Subsequent calls are lock-free. Pass "" to disable caching.
//   - exprIndices: which compiled expressions to evaluate.
//
// Returns results[i] = evaluation of expressions[exprIndices[i]], or nil for undefined.
func (se *StreamEvaluator) EvalMap(
	ctx context.Context, data map[string]json.RawMessage, schemaKey string, exprIndices []int,
) ([]any, error) {
	return se.evalInternal(ctx, nil, nil, data, nil, schemaKey, exprIndices)
}

// EvalPreparsed evaluates the specified expressions against an already-decoded
// JSON-like Go value (for example map[string]any or []any).
//   - data: pre-parsed input value. Skips the JSON decoding step used by EvalMany.
//     Other Go types are read as their JSON, as Expression.Eval reads them.
//   - schemaKey: external key identifying the event schema. On first encounter, builds
//     and caches a GroupPlan. Subsequent calls are lock-free. Pass "" to disable caching.
//   - exprIndices: which compiled expressions to evaluate.
//
// Returns results[i] = evaluation of expressions[exprIndices[i]], or nil for undefined.
// GJSON fast paths require raw JSON bytes and are not used; evaluation uses the AST.
func (se *StreamEvaluator) EvalPreparsed(
	ctx context.Context, data any, schemaKey string, exprIndices []int,
) ([]any, error) {
	return se.evalInternal(ctx, nil, data, nil, nil, schemaKey, exprIndices)
}

func (se *StreamEvaluator) evalInternal(
	ctx context.Context,
	data json.RawMessage,
	preparsed any,
	mapData map[string]json.RawMessage,
	vars map[string]any,
	schemaKey string,
	exprIndices []int,
) (results []any, err error) {
	defer recoverEvalPanic(&err)
	if len(exprIndices) == 0 {
		return nil, nil
	}

	// Load the current expression slice once; lock-free.
	expressions := *se.exprs.Load()

	var plan *GroupPlan
	if schemaKey != "" {
		var keyBuf [128]byte
		cacheKey := appendPlanCacheKey(keyBuf[:0], schemaKey, exprIndices)
		var ok bool
		plan, ok = se.cache.getBytes(cacheKey)
		if !ok {
			plan = buildPlan(expressions, exprIndices, se.shadowed)
			evicted := se.cache.Set(string(cacheKey), plan)
			if se.metrics != nil {
				se.metrics.OnCacheMiss(schemaKey)
				if evicted {
					se.metrics.OnEviction()
				}
			}
		} else if se.metrics != nil {
			se.metrics.OnCacheHit(schemaKey)
		}
	} else {
		plan = buildPlan(expressions, exprIndices, se.shadowed)
	}

	results = make([]any, len(exprIndices))
	batch := evalBatch{
		se: se, plan: plan, data: data, mapData: mapData, parsed: preparsed, parseAttempted: preparsed != nil, vars: vars,
		expressions: expressions, exprIndices: exprIndices,
	}
	for i, idx := range exprIndices {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if idx < 0 || idx >= len(expressions) {
			continue
		}
		expr := expressions[idx]
		if expr == nil {
			continue
		}
		result, err := batch.evalSingleExpr(ctx, i, idx, expr)
		if err != nil {
			return nil, err
		}
		results[i] = result
	}
	return results, nil
}

// evalBatch holds per-batch mutable state for EvalMany. The lazily-parsed JSON
// value is shared across all expressions in the batch — safe for read-only
// expressions (paths, comparisons, functions) which cover all current callers.
type evalBatch struct {
	se             *StreamEvaluator
	plan           *GroupPlan
	data           json.RawMessage
	mapData        map[string]json.RawMessage
	parsed         any
	parsedErr      error
	parseAttempted bool
	vars           map[string]any
	converted      bool // parsed and vars are in the evaluator's shapes
	// expressions and exprIndices are the batch's, so a map input is decoded
	// once, pruned to the keys the batch reads.
	expressions []*Expression
	exprIndices []int
}

// evalSingleExpr evaluates one expression, trying fast paths first (pure path,
// comparison, function) and falling back to full AST evaluation.
func (b *evalBatch) evalSingleExpr(ctx context.Context, i, idx int, expr *Expression) (any, error) {
	var start time.Time
	if b.se.metrics != nil {
		start = time.Now()
	}

	if result, done, err := b.tryFastPaths(i, idx, start, expr); done || err != nil {
		return result, err
	}

	return b.fullEval(ctx, idx, expr, start)
}

// tryFastPaths attempts pure-path, comparison, and function fast paths in order.
// Returns (result, true, nil) on success, (nil, false, nil) to signal fallback,
// or (nil, true, err) on error.
func (b *evalBatch) tryFastPaths(i, idx int, start time.Time, expr *Expression) (result any, done bool, err error) {
	// $exists treats a failed byte walk as handled false; skip when there are no bytes.
	if b.data == nil && b.mapData == nil {
		return nil, false, nil
	}

	if b.plan != nil && i < len(b.plan.ExprFastPath) && b.plan.ExprFastPath[i] && b.plan.FastPaths[i] != "" {
		r := resolveGjsonPath(b.data, b.mapData, b.plan.FastPaths[i])
		if r.Exists() {
			if b.se.metrics != nil {
				b.se.metrics.OnEval(idx, true, time.Since(start), nil)
			}
			return expr.fastValue(&r), true, nil
		}
	}

	if b.plan != nil && i < len(b.plan.CmpFast) && b.plan.CmpFast[i] != nil {
		if result, handled, err := evalComparison(b.plan.CmpFast[i], b.data, b.mapData); err != nil {
			if b.se.metrics != nil {
				b.se.metrics.OnEval(idx, true, time.Since(start), err)
			}
			return nil, true, err
		} else if handled {
			if b.se.metrics != nil {
				b.se.metrics.OnEval(idx, true, time.Since(start), nil)
			}
			return result, true, nil
		}
	}

	if b.plan != nil && i < len(b.plan.FuncFast) && b.plan.FuncFast[i] != nil {
		if result, handled, err := evalFunc(b.plan.FuncFast[i], b.data, b.mapData); err != nil {
			if b.se.metrics != nil {
				b.se.metrics.OnEval(idx, true, time.Since(start), err)
			}
			return nil, true, err
		} else if handled {
			if b.se.metrics != nil {
				b.se.metrics.OnEval(idx, true, time.Since(start), nil)
			}
			return result, true, nil
		}
	}

	if b.plan != nil && i < len(b.plan.BoolFast) && b.plan.BoolFast[i] != nil {
		if result, handled, err := evalBool(b.plan.BoolFast[i], b.data, b.mapData); err != nil {
			if b.se.metrics != nil {
				b.se.metrics.OnEval(idx, true, time.Since(start), err)
			}
			return nil, true, err
		} else if handled {
			if b.se.metrics != nil {
				b.se.metrics.OnEval(idx, true, time.Since(start), nil)
			}
			return result, true, nil
		}
	}

	return nil, false, nil
}

// fullEval performs full AST evaluation, lazily parsing JSON on first use.
func (b *evalBatch) fullEval(ctx context.Context, idx int, expr *Expression, start time.Time) (any, error) {
	if !b.parseAttempted {
		b.parseAttempted = true
		if b.mapData != nil {
			b.parsed, b.parsedErr = b.decodeMapData()
		} else if len(b.data) > 0 {
			b.parsed, b.parsedErr = evaluator.DecodeInput(b.data)
		}
	}
	if b.parsedErr != nil {
		return nil, b.parsedErr
	}
	if !b.converted {
		// Once per batch: EvalPreparsed's data and the vars are the
		// caller's Go values (see Expression.Eval).
		b.converted = true
		if b.data == nil && b.mapData == nil {
			b.parsed = convertGoFor(b.parsed, b.expressions, b.exprIndices, b.se.customEnv)
		}
		b.vars = evaluator.ConvertGoVars(b.vars)
	}
	parent := b.se.customEnv
	if parent == nil {
		parent = builtinEnv
	}
	result, err := expr.evalCore(ctx, b.parsed, parent, b.vars)
	if b.se.metrics != nil {
		b.se.metrics.OnEval(idx, false, time.Since(start), err)
	}
	if err != nil {
		return nil, err
	}
	return result, nil
}

// EvalOne evaluates a single expression against raw JSON bytes with schema caching.
func (se *StreamEvaluator) EvalOne(ctx context.Context, data json.RawMessage, schemaKey string, exprIndex int) (any, error) {
	results, err := se.EvalMany(ctx, data, schemaKey, []int{exprIndex})
	if err != nil || results == nil {
		return nil, err
	}
	return results[0], nil
}

// Stats returns cache statistics.
func (se *StreamEvaluator) Stats() StreamStats {
	return se.cache.Stats()
}

// appendPlanCacheKey appends the plan cache key for (schemaKey, exprIndices) to b.
func appendPlanCacheKey(b []byte, schemaKey string, exprIndices []int) []byte {
	b = append(b, schemaKey...)
	b = append(b, '|')
	for i, idx := range exprIndices {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendInt(b, int64(idx), 10)
	}
	return b
}

// buildPlan constructs a GroupPlan for the given expression indices.
func buildPlan(expressions []*Expression, exprIndices []int, shadowed map[string]struct{}) *GroupPlan {
	plan := &GroupPlan{
		FastPaths:    make([]string, len(exprIndices)),
		ExprFastPath: make([]bool, len(exprIndices)),
		CmpFast:      make([]*parser.ComparisonFastPath, len(exprIndices)),
		FuncFast:     make([]*parser.FuncFastPath, len(exprIndices)),
		BoolFast:     make([]*parser.BoolFastPath, len(exprIndices)),
	}
	hasPure, hasCmp, hasFunc, hasBool, needsDecode := false, false, false, false, false
	for i, idx := range exprIndices {
		if idx < 0 || idx >= len(expressions) {
			continue
		}
		expr := expressions[idx]
		if expr == nil {
			continue
		}
		switch {
		case expr.fastPath && len(expr.paths) == 1:
			plan.ExprFastPath[i] = true
			plan.FastPaths[i] = expr.paths[0]
			hasPure = true
		case expr.cmpFast != nil:
			plan.CmpFast[i] = expr.cmpFast
			hasCmp = true
		case expr.funcFast != nil && !isShadowed(shadowed, expr.funcFast.FunctionName()):
			plan.FuncFast[i] = expr.funcFast
			hasFunc = true
		case expr.boolFast != nil && !usesShadowedFunction(expr.boolFast, shadowed):
			plan.BoolFast[i] = expr.boolFast
			hasBool = true
		default:
			needsDecode = true
		}
	}
	if !hasPure {
		plan.FastPaths = nil
		plan.ExprFastPath = nil
	}
	if !hasCmp {
		plan.CmpFast = nil
	}
	if !hasFunc {
		plan.FuncFast = nil
	}
	if !hasBool || needsDecode {
		plan.BoolFast = nil
	}
	return plan
}

func isShadowed(shadowed map[string]struct{}, name string) bool {
	_, ok := shadowed[name]
	return ok
}

func usesShadowedFunction(b *parser.BoolFastPath, shadowed map[string]struct{}) bool {
	if b == nil || len(shadowed) == 0 {
		return false
	}
	if b.Op == parser.BoolFastNot && isShadowed(shadowed, "not") {
		return true
	}
	if b.Func != nil && isShadowed(shadowed, b.Func.FunctionName()) {
		return true
	}
	return usesShadowedFunction(b.Left, shadowed) || usesShadowedFunction(b.Right, shadowed)
}

// decodeMapData decodes the map input pruned to the keys the batch's
// expressions read. Only EvalMap passes a map, and it passes no variables:
// a variable can replace a builtin the key analysis assumed, so a map entry
// point that took variables would have to decode the whole map.
func (b *evalBatch) decodeMapData() (*evaluator.OrderedMap, error) {
	return decodeMapFor(b.mapData, b.expressions, b.exprIndices, b.se.customEnv)
}
