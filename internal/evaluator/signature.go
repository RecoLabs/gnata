package evaluator

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/recolabs/gnata/internal/parser"
)

// NewSignedBuiltin wraps the builtin name with its jsonata-js signature and
// arity, the number of parameters its jsonata-js implementation declares.
// validate turns on jsonata-js's argument validation; otherwise the
// signature only fills arguments left to the context.
func NewSignedBuiltin(name string, fn EnvAwareBuiltin, sig string, arity int, validate bool) (*SignedBuiltin, error) {
	sb := &SignedBuiltin{Name: name, Fn: fn, Arity: arity}
	if sig == "" {
		return sb, nil
	}
	specs, err := parser.ParseSig(sig)
	if err != nil {
		return nil, err
	}
	sb.Signature = compileSignature(specs)
	sb.Validated = validate
	return sb, nil
}

// checkCallArgs prepares the arguments of a call to fn as jsonata-js's
// validateArguments does: a typed lambda's or validated builtin's signature
// validates them, and any other signature checks only how many there are and
// fills a missing context argument from focus, read at every depth where
// it is taken (see readAll).
func checkCallArgs(fn any, args []any, focus any, env *Environment) ([]any, error) {
	var (
		sig      *Signature
		validate bool
	)
	switch f := fn.(type) {
	case *SignedBuiltin:
		sig, validate = f.Signature, f.Validated
	case *Lambda:
		sig, validate = f.Signature, true
	}
	switch {
	case sig == nil:
		return args, nil
	case validate:
		if sig.validatesAsGiven(args) {
			return args, nil
		}
		return sig.validateMatched(args, focus, env)
	case !sig.takes(len(args)):
		return nil, sig.mismatchError(args)
	case sig.injectsNothing(args):
		return args, nil
	default:
		return sig.injectMatched(args, focus, env)
	}
}

// Signature is a compiled jsonata-js function signature, such as
// "s-nn?:s". It follows jsonata-js's signature.validate: each argument maps
// to a type symbol, and the symbols are matched against the parameters the
// way its greedy backtracking regex does. Inject only fills arguments left to
// the context value (the '-' marker); Validate also checks and coerces the
// arguments.
//
// https://github.com/jsonata-js/jsonata/blob/v2.2.2/src/signature.js
type Signature struct {
	params      []sigParam
	variadic    bool // some parameter is '+'
	hasContext  bool // some parameter is '-'
	zeroMatches bool // a call without arguments matches: every parameter is optional
	// restOptional: there is no '+' and every parameter after the first is
	// optional and not left to the context, so fillsInOrder holds for one
	// argument the first parameter takes as it is.
	restOptional bool
	required     int // parameters that take at least one argument: neither optional nor filled by the context
}

// takes reports whether a call with nArgs arguments has as many as the
// signature allows, which jsonata-js requires whatever their types: a
// missing argument is no undefined one, so $count() raises T0410.
func (s *Signature) takes(nArgs int) bool {
	return nArgs >= s.required && (nArgs <= len(s.params) || s.variadic)
}

type sigParam struct {
	symbols  uint8 // accepted type symbols (see symbolBit), including 'm' for undefined where allowed
	optional bool  // '?', or '-', which jsonata-js turns into '?'
	variadic bool  // '+'
	lazy     bool  // takes as few arguments as it can, see parser.ParamSpec.Lazy
	context  bool  // '-'
	anyFocus bool  // the context value may have any type, see parser.ParamSpec.AnyContext
	array    bool  // type 'a', whose non-array arguments are wrapped in an array
	subtype  byte  // the content type of an array, or 0
}

// compileSignature compiles the parameters of a jsonata-js signature.
func compileSignature(specs []parser.ParamSpec) *Signature {
	params := make([]sigParam, len(specs))
	for i, spec := range specs {
		params[i] = sigParam{
			symbols:  paramSymbols(spec.Types),
			optional: (spec.Optional || spec.Context) && !spec.Variadic,
			variadic: spec.Variadic,
			lazy:     spec.Lazy,
			context:  spec.Context,
			anyFocus: spec.AnyContext,
			array:    len(spec.Types) == 1 && spec.Types[0] == 'a',
			subtype:  spec.ContentType,
		}
	}
	return &Signature{
		params:      params,
		variadic:    slices.ContainsFunc(params, func(p sigParam) bool { return p.variadic }),
		hasContext:  slices.ContainsFunc(params, func(p sigParam) bool { return p.context }),
		zeroMatches: !slices.ContainsFunc(params, func(p sigParam) bool { return !p.optional }),
		restOptional: len(params) > 0 && !slices.ContainsFunc(params, func(p sigParam) bool { return p.variadic }) &&
			!slices.ContainsFunc(params[1:], func(p sigParam) bool { return p.context || !p.optional }),
		required: requiredParams(params),
	}
}

// requiredParams returns how many of params take at least one argument.
func requiredParams(params []sigParam) int {
	required := 0
	for _, param := range params {
		if !param.optional && !param.context {
			required++
		}
	}
	return required
}

// sigSymbols are jsonata-js's type symbols, in the order of their bits;
// sigSymbol returns only these.
const sigSymbols = "asnblfom"

// allSymbols has the bit of every symbol in sigSymbols.
const allSymbols uint8 = 1<<len(sigSymbols) - 1

// symbolBit returns the bit for a jsonata-js type symbol, so the symbols a
// parameter accepts fit in one byte.
func symbolBit(symbol byte) uint8 {
	return symbolBits[symbol]
}

// symbolBits holds the bit of each symbol in sigSymbols, by symbol.
var symbolBits = func() (bits [256]uint8) {
	for i := range len(sigSymbols) {
		bits[sigSymbols[i]] = 1 << i
	}
	return bits
}()

// paramSymbols returns the argument symbols a parameter of the given types
// accepts, as the character classes jsonata-js builds for its regex: every
// type also accepts undefined ('m'), except a function.
func paramSymbols(types []byte) uint8 {
	if len(types) == 1 {
		switch types[0] {
		case 'a', 'x':
			return allSymbols
		case 'j':
			return allSymbols &^ symbolBit('f')
		case 'f':
			return symbolBit('f')
		case 'u':
			return symbolBit('b') | symbolBit('n') | symbolBit('s') | symbolBit('l') | symbolBit('m')
		}
	}
	bits := symbolBit('m')
	for _, t := range types {
		if strings.IndexByte(sigSymbols, t) >= 0 {
			bits |= symbolBit(t)
		}
	}
	return bits
}

// smallMatch bounds the arguments and parameters whose matching tables fit
// in stack buffers; every builtin call fits, so matching does not allocate.
const smallMatch = 8

// maxMatchCells bounds a matching table, so an absurdly wide lambda
// signature cannot allocate without limit on every call; a call needing a
// larger table is passed on unfilled and unvalidated.
const maxMatchCells = 1 << 16

// scratch returns buf resized to n, allocating only when buf is too small.
func scratch[T any](buf []T, n int) []T {
	if n > cap(buf) {
		return make([]T, n)
	}
	return buf[:n]
}

// Inject returns args with the focus inserted where the signature takes the
// context value. It returns args unchanged when no context argument is
// missing or when args do not match the signature, leaving the function to
// report the mismatch. It raises T0411 when the focus has the wrong type.
func (s *Signature) Inject(args []any, focus any) ([]any, error) {
	if s.injectsNothing(args) {
		return args, nil
	}
	return s.injectMatched(args, focus, nil)
}

// injectsNothing is Inject's shortcut: args are returned as given, without
// matching them against the signature.
func (s *Signature) injectsNothing(args []any) bool {
	return !s.hasContext || !s.fits(len(args)) || s.fillsInOrder(args, false)
}

// injectMatched is Inject without its shortcut, matching args against the
// signature. A focus it inserts is read at every depth in env, which may
// be nil (see readAll).
func (s *Signature) injectMatched(args []any, focus any, env *Environment) ([]any, error) {
	var countsBuf [smallMatch]int
	counts, ok := s.match(args, scratch(countsBuf[:], len(s.params)))
	if !ok {
		return args, nil
	}
	missing := 0
	for i, param := range s.params {
		if counts[i] == 0 && param.context {
			missing++
		}
	}
	if missing == 0 {
		return args, nil
	}
	injected := make([]any, 0, len(args)+missing)
	argIndex := 0
	for i, param := range s.params {
		if counts[i] == 0 && param.context {
			focus = env.readAll(focus)
			if err := checkFocus(param, focus, argIndex); err != nil {
				return nil, err
			}
			injected = append(injected, focus)
			continue
		}
		injected = append(injected, args[argIndex:argIndex+counts[i]]...)
		argIndex += counts[i]
	}
	return injected, nil
}

// fillsInOrder reports whether args, at most one per parameter, match the
// parameters in order and every parameter after them is optional and not
// left to the context. Taking each argument greedily, the jsonata-js regex
// then matches them that way, so neither Inject nor Validate changes them.
// A lazy parameter would rather take nothing, so none may take one here;
// with plain set, no argument may be undefined either, nor go to an 'a'
// parameter unless it is an array without a content type to check, since
// Validate would coerce or check it. A signature without '+' with as many
// arguments as parameters also needs no context: each parameter takes one,
// or args do not match.
func (s *Signature) fillsInOrder(args []any, plain bool) bool {
	if !plain {
		if s.variadic || len(args) >= len(s.params) {
			return !s.variadic
		}
		var symbolsBuf [smallMatch]uint8
		return s.fillsInOrderSymbols(argSymbols(args, symbolsBuf[:]))
	}
	if s.variadic || len(args) > len(s.params) {
		return false
	}
	for i, arg := range args {
		if !s.params[i].takesAsIs(arg, plain) {
			return false
		}
	}
	for _, param := range s.params[len(args):] {
		if param.context || !param.optional {
			return false
		}
	}
	return true
}

// takesAsIs reports whether param takes arg in order, as fillsInOrder
// requires of each argument.
func (param sigParam) takesAsIs(arg any, plain bool) bool {
	symbol := sigSymbol(arg)
	return !param.lazy && param.symbols&symbolBit(symbol) != 0 &&
		(!plain || arg != nil && (!param.array || symbol == 'a' && param.subtype == 0))
}

// Validate returns the arguments jsonata-js's signature.validate passes to
// the function: the focus where a '-' parameter matches nothing, a non-array
// argument of an 'a' parameter wrapped in an array, and otherwise args by
// position, so a parameter that matches nothing still takes the next
// argument. It raises T0410 when args do not match the signature, T0411 when
// the focus has the wrong type, and T0412 when an array has the wrong
// content type.
func (s *Signature) Validate(args []any, focus any) ([]any, error) {
	if s.validatesAsGiven(args) {
		return args, nil
	}
	return s.validateMatched(args, focus, nil)
}

// validatesAsGiven is Validate's shortcut: args are returned as given,
// without matching them against the signature.
func (s *Signature) validatesAsGiven(args []any) bool {
	if len(args) == 1 && s.restOptional && s.params[0].takesAsIs(args[0], true) {
		return true
	}
	return !s.fits(len(args)) || s.fillsInOrder(args, true)
}

// validateMatched is Validate without its shortcut, matching args against
// the signature. A focus it inserts is read at every depth in env, which
// may be nil (see readAll).
func (s *Signature) validateMatched(args []any, focus any, env *Environment) ([]any, error) {
	var countsBuf [smallMatch]int
	counts, ok := s.match(args, scratch(countsBuf[:], len(s.params)))
	if !ok {
		return nil, s.mismatchError(args)
	}
	// The symbols the regex matched are at symbolIndex, but jsonata-js
	// takes the arguments by position, at argIndex, which runs ahead once a
	// parameter that matched nothing has taken one. out stays nil while the
	// arguments passed are args[:argIndex], where an index past the end
	// stands for a trailing undefined, which no function can tell apart from
	// a missing argument.
	var out []any
	symbolIndex, argIndex := 0, 0
	pass := func(v any, unchanged bool) {
		if out == nil {
			if unchanged {
				argIndex++
				return
			}
			out = copyPrefix(args, argIndex, s.outputSize(len(args)))
		}
		out = append(out, v)
		argIndex++
	}
	for i, param := range s.params {
		if counts[i] == 0 && param.context {
			focus = env.readAll(focus)
			if err := checkFocus(param, focus, argIndex); err != nil {
				return nil, err
			}
			if out == nil {
				out = copyPrefix(args, argIndex, s.outputSize(len(args)))
			}
			out = append(out, focus)
			continue
		}
		if counts[i] == 0 {
			pass(argAt(args, argIndex), true)
			continue
		}
		for _, matched := range args[symbolIndex : symbolIndex+counts[i]] {
			symbol := sigSymbol(matched)
			arg := argAt(args, argIndex)
			if !param.array {
				pass(arg, true)
				continue
			}
			value, err := param.arrayArg(arg, symbol, counts[i] == 1, argIndex)
			if err != nil {
				return nil, err
			}
			pass(value, symbol == 'a' || symbol == 'm' && arg == nil)
		}
		symbolIndex += counts[i]
	}
	if out == nil {
		return args, nil
	}
	return out, nil
}

// argAt returns args[i], or undefined past the end of args.
func argAt(args []any, i int) any {
	if i < len(args) {
		return args[i]
	}
	return nil
}

// outputSize is how many arguments Validate can pass for nArgs: one per
// parameter, plus the arguments a '+' parameter takes.
func (s *Signature) outputSize(nArgs int) int {
	if s.variadic {
		return nArgs + len(s.params)
	}
	return len(s.params)
}

// copyPrefix returns a copy of args[:n], with undefined for indexes past the
// end of args, with room for size arguments in all.
func copyPrefix(args []any, n, size int) []any {
	out := append(make([]any, 0, max(size, n)), args[:min(n, len(args))]...)
	for len(out) < n {
		out = append(out, nil)
	}
	return out
}

// arrayArg returns the argument an 'a' parameter passes for arg, whose
// matched symbol is symbol: undefined stays undefined, an array is checked
// against the content type as jsonata-js does (every item has the type of
// the first), and anything else becomes a one-item array. single reports
// whether the parameter matched just this argument. jsonata-js checks the
// content of whatever value is at the argument's position, which after a
// skipped parameter can be a string or an object with a length; only an
// array is checked here.
func (param sigParam) arrayArg(arg any, symbol byte, single bool, argIndex int) (any, error) {
	switch symbol {
	case 'm':
		return nil, nil
	case 'a':
		if items, isArray := AsArray(arg); isArray && param.subtype != 0 && len(items) > 0 {
			first := sigSymbol(items[0])
			if first != param.subtype || slices.ContainsFunc(items, func(item any) bool { return sigSymbol(item) != first }) {
				return nil, contentTypeError(param, argIndex)
			}
		}
		return arg, nil
	}
	if param.subtype != 0 && (!single || symbol != param.subtype) {
		return nil, contentTypeError(param, argIndex)
	}
	return []any{arg}, nil
}

// checkFocus raises T0411 when focus cannot fill the context parameter at
// argument index argIndex.
func checkFocus(param sigParam, focus any, argIndex int) error {
	if param.anyFocus || param.symbols&symbolBit(sigSymbol(focus)) != 0 {
		return nil
	}
	return &JSONataError{
		Code:    "T0411",
		Message: fmt.Sprintf("context value is not a compatible type with argument %d", argIndex+1),
	}
}

func contentTypeError(param sigParam, argIndex int) error {
	return &JSONataError{
		Code:    "T0412",
		Message: fmt.Sprintf("argument %d must be an array of %c", argIndex+1, param.subtype),
	}
}

// mismatchError reports the argument jsonata-js blames when args do not
// match: it matches ever longer prefixes of the parameters against the start
// of the arguments, and blames the one after the longest prefix's match.
// Whether a prefix matches only gets less likely as it grows, so a binary
// search finds the longest. Prefixes too wide for maxMatchCells are not
// tried, so an absurdly wide signature may blame an earlier argument.
func (s *Signature) mismatchError(args []any) error {
	symbols := argSymbols(args, nil)
	if !s.variadic && len(symbols) > len(s.params) {
		// Each parameter takes at most one argument.
		symbols = symbols[:len(s.params)]
	}
	longest := 0
	for low, high := 1, min(len(s.params), maxMatchCells/(len(symbols)+1)-1); low <= high; {
		mid := (low + high) / 2
		if _, _, ok := s.solve(symbols, mid, false, nil); ok {
			longest, low = mid, mid+1
		} else {
			high = mid - 1
		}
	}
	_, matched, _ := s.solve(symbols, longest, false, nil)
	return &JSONataError{
		Code:    "T0410",
		Message: fmt.Sprintf("argument %d does not match function signature", matched+1),
	}
}

// argSymbols returns the type symbol of each argument, in buf when it is
// large enough.
func argSymbols(args []any, buf []uint8) []uint8 {
	symbols := scratch(buf, len(args))
	for i, arg := range args {
		symbols[i] = symbolBit(sigSymbol(arg))
	}
	return symbols
}

// fits reports whether matching nArgs arguments needs a table within
// maxMatchCells.
func (s *Signature) fits(nArgs int) bool {
	nParams := len(s.params)
	if s.variadic {
		return (nParams+1)*(nArgs+1) <= maxMatchCells
	}
	return nArgs > nParams || (nParams+1)*(nParams-nArgs+1) <= maxMatchCells
}

// match returns how many arguments each parameter takes, choosing as the
// jsonata-js regex does: each parameter takes as many arguments as it can
// (as few, for a lazy one) while the rest still match.
func (s *Signature) match(args []any, counts []int) ([]int, bool) {
	if len(args) == 0 {
		if !s.zeroMatches {
			return nil, false
		}
		clear(counts)
		return counts, true
	}
	var symbolsBuf [smallMatch]uint8
	return s.matchSymbols(argSymbols(args, symbolsBuf[:]), counts)
}

// matchSymbols is match for arguments with the given symbol bits, one per
// argument.
func (s *Signature) matchSymbols(symbols []uint8, counts []int) ([]int, bool) {
	if !s.variadic {
		return s.matchFixed(symbols, counts)
	}
	counts, _, ok := s.solve(symbols, len(s.params), true, counts)
	return counts, ok
}

// solve matches the arguments with the given symbols against the first
// nParams parameters, as the regex of those parameters does: anchored, it
// must take every argument; unanchored, as many from the start as it takes,
// which it also returns. A table of which suffixes of the arguments match
// which suffixes of the parameters replaces backtracking; the caller keeps
// it within maxMatchCells.
func (s *Signature) solve(symbols []uint8, nParams int, anchored bool, counts []int) (_ []int, matched int, ok bool) {
	nArgs := len(symbols)
	width := nArgs + 1
	// reach[p*width+a] reports whether args[a:] match params[p:nParams];
	// filling it is linear in params × args.
	var reachBuf [(smallMatch + 1) * (smallMatch + 1)]bool
	reach := scratch(reachBuf[:], (nParams+1)*width)
	for a := range width {
		reach[nParams*width+a] = !anchored || a == nArgs
	}
	for p := nParams - 1; p >= 0; p-- {
		param := s.params[p]
		for a := nArgs; a >= 0; a-- {
			matched := param.optional && reach[(p+1)*width+a]
			if a < nArgs && param.symbols&symbols[a] != 0 {
				// Take args[a], then stop or, for '+', take more.
				matched = matched || reach[(p+1)*width+a+1] || (param.variadic && reach[p*width+a+1])
			}
			reach[p*width+a] = matched
		}
	}
	if !reach[0] {
		return nil, 0, false
	}
	counts = counts[:0]
	a := 0
	for p := range nParams {
		param := s.params[p]
		most := 0
		for a+most < nArgs && (most == 0 || param.variadic) && param.symbols&symbols[a+most] != 0 {
			most++
		}
		least := 1
		if param.optional {
			least = 0
		}
		n := -1
		for take := most; take >= least; take-- {
			if reach[(p+1)*width+a+take] && (n < 0 || param.lazy) {
				n = take
			}
		}
		counts = append(counts, n)
		a += n
	}
	return counts, a, true
}

// matchFixed is match for a signature without '+', where each parameter
// takes at most one argument. Its table is indexed by how many parameters
// were skipped, at most len(params) - len(args), so a wide signature called
// with most of its arguments stays linear; the caller keeps it within
// maxMatchCells.
func (s *Signature) matchFixed(symbols []uint8, counts []int) ([]int, bool) {
	nArgs, nParams := len(symbols), len(s.params)
	skips := nParams - nArgs
	if skips < 0 {
		return nil, false
	}
	width := skips + 1
	// reach[p*width+k] reports whether params[p:] match the arguments left
	// after skipping k of params[:p], that is args[p-k:].
	var reachBuf [(smallMatch + 1) * (smallMatch + 1)]bool
	reach := scratch(reachBuf[:], (nParams+1)*width)
	reach[nParams*width+skips] = true
	for p := nParams - 1; p >= 0; p-- {
		param := s.params[p]
		for k := 0; k <= skips && k <= p; k++ {
			a := p - k
			if a > nArgs {
				continue
			}
			matched := a < nArgs && param.symbols&symbols[a] != 0 && reach[(p+1)*width+k]
			if !matched && param.optional && k < skips {
				matched = reach[(p+1)*width+k+1]
			}
			reach[p*width+k] = matched
		}
	}
	if !reach[0] {
		return nil, false
	}
	counts = counts[:0]
	k := 0
	for p, param := range s.params {
		a := p - k
		take := a < nArgs && param.symbols&symbols[a] != 0 && reach[(p+1)*width+k]
		skip := param.optional && k < skips && reach[(p+1)*width+k+1]
		if take && (!skip || !param.lazy) {
			counts = append(counts, 1)
			continue
		}
		counts = append(counts, 0)
		k++
	}
	return counts, true
}

// sigSymbol returns the jsonata-js signature symbol for a value.
func sigSymbol(v any) byte {
	switch v.(type) {
	case string:
		return 's'
	case float64, json.Number:
		return 'n'
	case bool:
		return 'b'
	case JSONNull:
		return 'l'
	case []any, ConsArray, KeptArray, RawSequence, *Sequence:
		return 'a'
	case *OrderedMap, map[string]any:
		return 'o'
	}
	if IsFunction(v) {
		return 'f'
	}
	return 'm'
}
