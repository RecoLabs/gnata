package evaluator

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/recolabs/gnata/internal/decimal"
	"github.com/recolabs/gnata/internal/parser"
)

// defaultMaxCallDepth is the maximum recursive call depth before U1001 is returned.
// Matches the JSONata reference implementation's default.
const defaultMaxCallDepth = 100

// inlineBindingCap is the number of variable bindings an Environment stores
// inline before spilling to a map. Most child environments created per-eval
// bind only "$" (and occasionally one more, e.g. a lambda parameter or a
// path index variable), so this avoids a map allocation on the common path.
const inlineBindingCap = 2

// callCounter tracks the current recursive call depth across all child environments.
// A pointer is shared so all nested envs increment/decrement the same counter.
type callCounter struct {
	// The field widths and the packed flags keep the struct at 64 bytes, an
	// allocation size class; it is allocated per evaluation.
	depth       int32
	max         int32
	maxSequence int32  // 0 = unlimited; guardrail set via WithSequence (error D2015)
	nested      uint16 // nesting budget spent by calls in progress, see callNested
	evalDepth   int8   // $eval nesting, capped by IncrEvalDepth
	flags       counterFlags

	// nowMillis is the evaluation's timestamp, captured on first use so every
	// $now, $millis and $toMillis call in one evaluation sees the same instant.
	nowMillis int64

	// rare holds what few evaluations need, nil until one does, so that the
	// others pay one pointer: the WithTimeout guardrail and the conversions
	// of the caller's Go values.
	rare *rareState
	// ctx is the evaluation's context, shared by every environment using this
	// counter (see SetContext).
	ctx context.Context

	// applyFocus is the context of the call that entered the lambda being
	// evaluated, which a call in tail position of its body takes.
	applyFocus any
}

// counterFlags are a callCounter's booleans, packed into one byte.
type counterFlags uint8

const (
	stackIsLimit counterFlags = 1 << iota // max was set via the WithStack guardrail (error D1011 instead of U1001)
	hasNow                                // nowMillis has been captured
	unreadArgs                            // the lambda call being entered takes its arguments as readTop returns them (see ApplyUnread)
	unreadResult                          // the function being called has its result read as readTop reads it (see invokeRead)
)

// maxNestedCalls bounds the nesting budget of calls in progress into partial
// applications, compositions, wrappers of builtin function arguments,
// transforms, builtins passed as higher-order functions' callbacks, and
// lambdas with deep bodies (see lambdaFreeDepth). Each calls further
// functions on the Go stack and the call depth does not count it, so a long
// chain of them would overflow the Go stack, which cannot be recovered. It
// is fixed, unlike the call depth WithStack sets. Native builds have room
// for far more, but under js/wasm in Node with go_js_wasm_exec's 8 MB stack,
// the stack CI runs, $sort comparators that are partial applications, the
// costliest unit measured, overflow at about 12,500 on a fresh stack and at
// about 4,900 once an earlier chain in the same evaluation has grown it, and
// 100 lambda calls with grouping-constructor bodies overflow a grown stack at
// about 16,000 levels: the limit stays about a third of the former and, with
// lambdaFreeDepth, about half of the latter. Hosts with a smaller stack,
// such as Node's default, can overflow below the limit.
const maxNestedCalls = 1_500

// callCounter.nested must hold maxNestedCalls.
const _ uint16 = maxNestedCalls

// callNested calls call, spending cost of the nesting budget while it runs,
// or returns U1001 when the budget does not cover it.
func (c *callCounter) callNested(cost int, call func() (any, error)) (any, error) {
	if int(c.nested)+cost > maxNestedCalls {
		return nil, &JSONataError{
			Code:    "U1001",
			Message: fmt.Sprintf("stack overflow error: nested calls exceeded the nesting budget of %d", maxNestedCalls),
		}
	}
	c.nested += uint16(cost)
	result, err := call()
	c.nested -= uint16(cost)
	return result, err
}

type deadlineState struct {
	at    time.Time
	ticks uint32
	hit   bool
}

// rareState is the part of a callCounter few evaluations need.
type rareState struct {
	// deadline is the WithTimeout guardrail, its time zero when unset. It
	// is polled from Err rather than enforced with a context timer, so it
	// needs no timer goroutine and still fires inside a synchronous call on
	// single-threaded WebAssembly hosts.
	deadline deadlineState
	// origins are the conversions the evaluation has made, nil when none
	// (see GoOrigins).
	origins *GoOrigins
}

// rareState returns c's rareState, made when nil.
func (c *callCounter) rareState() *rareState {
	if c.rare == nil {
		c.rare = new(rareState)
	}
	return c.rare
}

// deadlinePollMask spaces out time.Now calls: the deadline is checked on the
// first poll and then every 128th, keeping the per-node cost to a counter.
const deadlinePollMask = 127

// ErrDeadlineExceeded is returned by Err once the guardrail deadline passes.
var ErrDeadlineExceeded = errors.New("gnata: evaluation deadline exceeded")

// binding is one name/value pair stored inline on an Environment.
type binding struct {
	name  string
	value any
}

// Environment holds variable bindings for an evaluation context.
// It forms a linked chain for lexical scoping.
//
// Bindings are stored in the inline array until more than inlineBindingCap
// accumulate, at which point they're moved into bindings (a lazily-allocated
// map) and inline is no longer consulted. This keeps the common per-eval
// child environment (bound to "$" and little else) allocation-free beyond
// the Environment struct itself.
type Environment struct {
	parent  *Environment
	inline  [inlineBindingCap]binding
	inlineN int8
	// plainInline marks, by inline slot, the bindings to an array of two or
	// more items that jsonata-js holds as a plain array rather than a
	// sequence (see argShape and markPlainArray).
	plainInline uint8
	// hasDeadline mirrors whether the call counter has a WithTimeout deadline
	// so Err's fast path needs no pointer chase. SetDeadline is called before
	// evaluation starts, and child environments inherit it. It sits beside
	// inlineN to reuse that field's padding.
	hasDeadline bool
	// tuple marks an environment holding one tuple's bindings in a path's
	// tuple stream (see mergeGroupEnvs). It also fits in inlineN's padding,
	// leaving the inline slots to the tuple's own bindings.
	tuple bool
	// sequenceLimited mirrors whether the call counter has a WithSequence
	// limit, so that without one CheckSequence returns at once and the work
	// done only to check it is skipped. It is set with the limit before
	// evaluation starts, and children inherit it.
	sequenceLimited bool
	// decimalPrecision is the significant digits set via WithDecimalPrecision
	// (0 = float64 only), inherited by children. At most 100, so it fits in
	// the padding after sequenceLimited.
	decimalPrecision uint8
	// unread marks an environment with variables that hold values as
	// readTop returns them: a lambda's parameters (see ApplyUnread) or a
	// variable the expression bound (see evalShapedBind). lookupGiven
	// reports its variables as given, so that each is read where the
	// expression reads it.
	unread bool
	// goValues marks an evaluation whose input and variables are the
	// caller's Go values (see ReadGoValues). Children inherit it, and a
	// lambda's body takes it from its closure or its caller, so the check
	// made wherever a value is read is one field load.
	goValues bool
	bindings map[string]any // nil until inline overflows
	// plainArrays is plainInline for bindings, nil until one is marked.
	plainArrays map[string]struct{}
	calls       *callCounter // shared call-depth counter; nil inherits from parent
	// done caches ctx.Done() so the per-node cancellation check in Eval is a
	// nil check for non-cancellable contexts instead of a walk up both the
	// environment chain and the context.valueCtx chain.
	done <-chan struct{}
}

// NewEnvironment creates a root environment with no bindings.
func NewEnvironment() *Environment {
	return &Environment{
		calls: &callCounter{max: defaultMaxCallDepth},
	}
}

// NewChildEnvironment creates a child scope inheriting from parent.
func NewChildEnvironment(parent *Environment) *Environment {
	env := &Environment{parent: parent}
	if parent != nil {
		env.calls = parent.callCounter()
		env.done = parent.done
		env.hasDeadline = parent.hasDeadline
		env.sequenceLimited = parent.sequenceLimited
		env.decimalPrecision = parent.decimalPrecision
		env.goValues = parent.goValues
	}
	return env
}

// callCounter returns the shared call counter, walking up the chain if needed.
func (e *Environment) callCounter() *callCounter {
	if e == nil {
		return &callCounter{max: defaultMaxCallDepth}
	}
	if e.calls != nil {
		return e.calls
	}
	return e.parent.callCounter()
}

// Bind sets a variable in this environment.
func (e *Environment) Bind(name string, value any) {
	if e.bindings != nil {
		e.bindings[name] = value
		if e.plainArrays != nil {
			delete(e.plainArrays, name)
		}
		return
	}
	for i := range e.inlineN {
		if e.inline[i].name == name {
			e.inline[i].value = value
			e.plainInline &^= 1 << i
			return
		}
	}
	if e.inlineN < inlineBindingCap {
		e.inline[e.inlineN] = binding{name: name, value: value}
		e.inlineN++
		return
	}
	// Overflow: spill the inline bindings into a map and clear inline state
	// so later lookups only need to check one representation.
	e.bindings = make(map[string]any, inlineBindingCap+1)
	for i := range e.inlineN {
		e.bindings[e.inline[i].name] = e.inline[i].value
		if e.plainInline&(1<<i) != 0 {
			e.markPlainArray(e.inline[i].name)
		}
	}
	e.bindings[name] = value
	e.inlineN, e.plainInline = 0, 0
}

// markPlainArray records that name, bound here, holds an array of two or
// more items that is a plain array in jsonata-js; a later Bind of name
// clears the mark.
func (e *Environment) markPlainArray(name string) {
	if e.bindings == nil {
		for i := range e.inlineN {
			if e.inline[i].name == name {
				e.plainInline |= 1 << i
			}
		}
		return
	}
	if e.plainArrays == nil {
		e.plainArrays = make(map[string]struct{}, 1)
	}
	e.plainArrays[name] = struct{}{}
}

// boundPlainArray reports whether the scope that binds name marked its
// value a plain array (see markPlainArray).
func (e *Environment) boundPlainArray(name string) bool {
	for ; e != nil; e = e.parent {
		if e.bindings != nil {
			if _, found := e.bindings[name]; found {
				_, plain := e.plainArrays[name]
				return plain
			}
			continue
		}
		for i := range e.inlineN {
			if e.inline[i].name == name {
				return e.plainInline&(1<<i) != 0
			}
		}
	}
	return false
}

// rootInputKey binds the input jsonata-js wraps as one item when it is an
// array; a character outside JSONata identifiers keeps it from colliding.
const rootInputKey = "%%root"

// SetRootInput records data as the root input: the evaluation's input, or the
// context argument of $eval.
func (e *Environment) SetRootInput(data any) {
	e.Bind(rootInputKey, data)
}

// ReadGoValues makes the evaluation read its input and variables as the
// caller's Go values, converting each one where the expression reads it
// (see readAll). shared, when not nil, is the GoOrigins the conversions are
// recorded in, as for the expressions of one batch over the same data;
// otherwise one is made on the first conversion. Like SetContext, it must
// be called after ResetCallCounter and before evaluation starts.
func (e *Environment) ReadGoValues(shared *GoOrigins) {
	e.goValues = true
	if shared != nil {
		e.shareGoOrigins(shared)
	}
}

func (e *Environment) shareGoOrigins(shared *GoOrigins) {
	e.callCounter().rareState().origins = shared
}

// GoOrigins returns the conversions the evaluation has made, nil when it
// has made none.
func (e *Environment) GoOrigins() *GoOrigins {
	// Most evaluations make none: answered here, so that the check is
	// inlined.
	if e != nil && e.calls != nil && e.calls.rare == nil {
		return nil
	}
	return e.goOrigins()
}

func (e *Environment) goOrigins() *GoOrigins {
	if e == nil {
		return nil
	}
	rare := e.callCounter().rare
	if rare == nil {
		return nil
	}
	return rare.origins
}

// makeGoOrigins returns the evaluation's GoOrigins, making one when it has
// none yet. It is kept on the call counter rather than bound in an
// environment, since a lambda another evaluation returned runs in that
// evaluation's environments under this one's counter.
func (e *Environment) makeGoOrigins() *GoOrigins {
	rare := e.callCounter().rareState()
	if rare.origins == nil {
		rare.origins = new(GoOrigins)
	}
	return rare.origins
}

// Parent returns the parent environment (nil for root environments).
func (e *Environment) Parent() *Environment {
	return e.parent
}

// Lookup looks up a variable, walking the parent chain.
// Returns (nil, false) if not found.
func (e *Environment) Lookup(name string) (any, bool) {
	if v, ok := e.LookupDirect(name); ok {
		return v, true
	}
	if e.parent != nil {
		return e.parent.Lookup(name)
	}
	return nil, false
}

// lookupGiven is Lookup, also reporting whether the variable is one an
// evaluation was given, the input as $$ or a variable passed to it, rather
// than one the expression bound: it is bound in an evaluation's own
// environment, the outermost one sharing its call counter. That may be an
// earlier evaluation's, for a lambda it returned, whose variables this one
// reads as that one did. It also holds for a binding of the environment
// the evaluations share, such as a custom function, and for the parameters
// of such a lambda, which reading again costs a check. A variable of an
// environment marked unread is reported as given too: it may hold a value
// as readTop returns it.
func (e *Environment) lookupGiven(name string) (val any, given, found bool) {
	for env := e; env != nil; env = env.parent {
		if v, ok := env.LookupDirect(name); ok {
			return v, env.unread || env.parent == nil || env.parent.calls != env.calls, true
		}
	}
	return nil, false, false
}

// ResetCallCounter installs a fresh call-depth counter on this environment,
// decoupling it from any inherited parent counter. Use this when creating a
// per-eval child environment from a shared parent to avoid cross-eval interference.
func (e *Environment) ResetCallCounter() {
	e.calls = &callCounter{max: defaultMaxCallDepth}
}

// IncrEvalDepth increments the $eval nesting counter and returns an error if
// the maximum depth is exceeded; a maximum above 126 counts as 126. Must be
// paired with DecrEvalDepth via defer.
func (e *Environment) IncrEvalDepth(maxDepth int) error {
	c := e.callCounter()
	c.evalDepth++
	if int(c.evalDepth) > min(maxDepth, math.MaxInt8-1) {
		c.evalDepth--
		return &JSONataError{Code: "D3121", Message: "$eval: maximum nesting depth exceeded"}
	}
	return nil
}

// Now returns the evaluation's timestamp at millisecond precision, the same
// for every call within one evaluation as jsonata-js requires.
func (e *Environment) Now() time.Time {
	c := e.callCounter()
	if c.flags&hasNow == 0 {
		c.nowMillis = time.Now().UnixMilli()
		c.flags |= hasNow
	}
	return time.UnixMilli(c.nowMillis).UTC()
}

// DecrEvalDepth decrements the $eval nesting counter.
func (e *Environment) DecrEvalDepth() {
	c := e.callCounter()
	c.evalDepth--
}

// SetMaxStackDepth overrides the recursion depth limit as a guardrail: once set,
// exceeding it returns error D1011 instead of the default U1001.
func (e *Environment) SetMaxStackDepth(n int) {
	c := e.callCounter()
	c.max = clampInt32(n)
	c.flags |= stackIsLimit
}

// SetMaxSequence sets the guardrail sequence-length limit (0 = unlimited).
// Exceeding it at a checked growth site returns error D2015.
func (e *Environment) SetMaxSequence(n int) {
	e.callCounter().maxSequence = clampInt32(n)
	e.sequenceLimited = n > 0
}

// clampInt32 saturates a configured limit to the int32 range; larger limits
// are effectively unbounded.
func clampInt32(n int) int32 {
	return int32(max(min(n, math.MaxInt32), math.MinInt32))
}

// SetDecimalPrecision enables decimal arithmetic to digits significant digits
// (0 = disabled) for this environment and children created after it.
func (e *Environment) SetDecimalPrecision(digits int) {
	e.decimalPrecision = uint8(digits)
}

// DecimalPrecision returns the decimal precision in significant digits, or 0 when disabled.
func (e *Environment) DecimalPrecision() int {
	if !decimal.Enabled {
		return 0
	}
	return int(e.decimalPrecision)
}

// CheckSequence returns a D2015 error if n exceeds the configured sequence
// guardrail. No-op when no guardrail is set.
func (e *Environment) CheckSequence(n int) error {
	if !e.sequenceLimited {
		return nil
	}
	c := e.callCounter()
	if c.maxSequence > 0 && n > int(c.maxSequence) {
		return &JSONataError{Code: "D2015", Message: fmt.Sprintf("The maximum sequence length of %d was exceeded", c.maxSequence)}
	}
	return nil
}

// Context returns the evaluation's context.Context, or context.Background()
// when none was set.
func (e *Environment) Context() context.Context {
	if c := e.callCounter(); c.ctx != nil {
		return c.ctx
	}
	return context.Background()
}

// SetContext sets the evaluation's context. It is stored on the call counter,
// so it must be called after ResetCallCounter and before evaluation creates
// child environments, which inherit the cached Done channel.
func (e *Environment) SetContext(ctx context.Context) {
	e.callCounter().ctx = ctx
	e.done = nil
	if ctx != nil {
		e.done = ctx.Done()
	}
}

// Err reports why evaluation must stop: the context's cancellation error, or
// ErrDeadlineExceeded once the WithTimeout deadline has passed. To keep the
// per-node cost to a counter increment, the clock is read only on every
// deadlinePollMask+1 calls; errNow reads it unconditionally.
func (e *Environment) Err() error {
	// Inlinable fast path for the common case: a context that can never be
	// cancelled and no WithTimeout deadline. Err runs on every Eval node.
	if e.done == nil && !e.hasDeadline {
		return nil
	}
	return e.errSlow()
}

func (e *Environment) errSlow() error {
	if err := e.ctxErr(); err != nil {
		return err
	}
	return e.deadlineErr(false)
}

// errNow is Err with an unconditional clock read. It is used at function-call
// boundaries, where a single call (a builtin over a large value, or a slow
// custom function) can take arbitrarily long, so the deadline overrun stays
// bounded by one call rather than by deadlinePollMask calls.
func (e *Environment) errNow() error {
	if e.done == nil && !e.hasDeadline {
		return nil
	}
	if err := e.ctxErr(); err != nil {
		return err
	}
	return e.deadlineErr(true)
}

// ctxErr reports the context's cancellation error. A nil done means the
// context (if any) can never be cancelled.
func (e *Environment) ctxErr() error {
	if e.done == nil {
		return nil
	}
	select {
	case <-e.done:
		return e.Context().Err()
	default:
		return nil
	}
}

func (e *Environment) deadlineErr(force bool) error {
	c := e.calls
	if c == nil {
		c = e.callCounter()
	}
	if c.rare == nil || c.rare.deadline.at.IsZero() {
		return nil
	}
	d := &c.rare.deadline
	if d.hit {
		return ErrDeadlineExceeded
	}
	d.ticks++
	if (force || d.ticks&deadlinePollMask == 1) && !time.Now().Before(d.at) {
		d.hit = true
		return ErrDeadlineExceeded
	}
	return nil
}

// SetDeadline sets the evaluation deadline enforced by Err (zero = none).
func (e *Environment) SetDeadline(t time.Time) {
	c := e.callCounter()
	if c.rare != nil || !t.IsZero() {
		c.rareState().deadline = deadlineState{at: t}
	}
	e.hasDeadline = !t.IsZero()
}

// DeadlineExceeded reports whether Err has observed the deadline passing.
func (e *Environment) DeadlineExceeded() bool {
	rare := e.callCounter().rare
	return rare != nil && rare.deadline.hit
}

// Range iterates over the bindings in this environment (not parents).
func (e *Environment) Range(fn func(name string, val any)) {
	if e.bindings != nil {
		for k, v := range e.bindings {
			fn(k, v)
		}
		return
	}
	for i := range e.inlineN {
		fn(e.inline[i].name, e.inline[i].value)
	}
}

// LookupDirect checks only the direct bindings (no parent chain walk).
func (e *Environment) LookupDirect(name string) (any, bool) {
	if e.bindings != nil {
		v, ok := e.bindings[name]
		return v, ok
	}
	for i := range e.inlineN {
		if e.inline[i].name == name {
			return e.inline[i].value, true
		}
	}
	return nil, false
}

// BuiltinFunction is a native Go function implementing a JSONata built-in.
// args are the evaluated arguments; focus is the current context value.
type BuiltinFunction func(args []any, focus any) (any, error)

// EnvAwareBuiltin is a built-in function that receives the current evaluation
// environment. This is required for functions that need to dispatch callbacks
// with the correct per-evaluation call counter (HOFs like $map, $filter) or
// that create child scopes ($eval).
type EnvAwareBuiltin func(args []any, focus any, env *Environment) (any, error)

// SignedBuiltin is a native function value: a builtin with its name,
// jsonata-js signature and arity; or, with no name or signature, a partial
// application or composition with its arity, or a wrapper that applies a
// function argument (Argument, never itself a wrapper) with a null context.
// Every call except a partial application fills a missing context argument
// from the call's context and, when Validated is set, validates its
// arguments, as jsonata-js's apply does.
type SignedBuiltin struct {
	Name      string // the builtin's name; "" for a partial application, composition or argument wrapper
	Fn        EnvAwareBuiltin
	Plain     BuiltinFunction // Fn without its environment, called directly when set
	Signature *Signature      // nil: no signature
	Validated bool            // validate the arguments against Signature, not just fill the context
	Arity     int             // parameters of the jsonata-js implementation, for HOF callbacks; -1 if unknown
	Argument  any             // a function argument this applies with a null context, or nil
	// CallsLambdas reports that a wrapper calls only lambdas directly, so
	// the call depth bounds it and it spends no nesting budget.
	CallsLambdas bool
	// ShapeArgs reports that the builtin looks only at its arguments' own
	// shape, or reads what it takes from inside them itself (see
	// ReadGoValue), so they need not be read at every depth first.
	ShapeArgs bool
	// UnreadResult reports that the builtin returns items of an argument
	// and asks, with TakeUnreadResult, whether to read them at every
	// depth first.
	UnreadResult bool
}

// isWrapper reports whether sb is a partial application, composition or
// function-argument wrapper, which calls the function it wraps.
func (sb *SignedBuiltin) isWrapper() bool {
	return sb.Name == ""
}

// IsFunction reports whether v is a function value, including a regex,
// which jsonata-js treats as a function.
func IsFunction(v any) bool {
	switch v.(type) {
	case BuiltinFunction, EnvAwareBuiltin, *Lambda, *SignedBuiltin, *RegexLiteral:
		return true
	}
	return false
}

// Lambda represents a user-defined function (lambda expression).
type Lambda struct {
	Params        []string     // parameter names
	Body          *parser.Node // function body AST node
	Closure       *Environment // lexical scope at definition site
	Thunk         bool         // for tail-call optimization
	Signature     *Signature   // validates every call; nil without a signature
	CapturedFocus any          // focus ($) at definition time, which the body evaluates against
	DeepBody      int          // nesting budget each call spends, see lambdaFreeDepth
}
