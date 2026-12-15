package evaluator

import (
	"encoding/json"
	"reflect"
	"slices"
	"unsafe"
)

// rememberCleanAfter is how many values a walk that found nothing to
// convert must have covered for readAll to remember the map or array, so
// that reading it again skips the walk. A smaller one is cheaper to walk
// again than to remember.
const rememberCleanAfter = 1 << 6

// rememberFlatAfter is rememberCleanAfter for a map or array of scalars
// alone, as a path over an array's items builds for every evaluation:
// walking one again reads its items in order and follows no pointer.
const rememberFlatAfter = 1 << 10

// flatUpTo reports whether v is a map or array of at most limit scalars.
func flatUpTo(v any, limit int) bool {
	n, flat := holdsScalars(v)
	return flat && n <= limit
}

// readPair is a value of the caller's and what it was converted to. Holding
// the value keeps its address, which identifies it, from being reused.
type readPair struct {
	orig any
	out  any
	// at is GoOrigins.changes when the value was read.
	at uint32
	// clean marks a map or array that needed no conversion, which reads
	// as itself whatever changed since.
	clean bool
}

// reread returns what reading a value gives now, out, or what it gave
// before, was, when the two read the same: the conversion out came from,
// which added the records from madeBefore on, is then forgotten. A value
// read again after every call of a custom function would otherwise hold a
// copy for each.
func (o *GoOrigins) reread(was readPair, seen bool, out any, madeBefore int) any {
	if !seen || !sameRead(was.out, out, 0) {
		return out
	}
	if o.index != nil {
		for _, p := range o.made[madeBefore:] {
			delete(o.index, p.key)
		}
	}
	clear(o.made[madeBefore:])
	o.made = o.made[:madeBefore]
	return was.out
}

// sameReadDepth bounds sameRead's recursion: values nested deeper are
// taken to differ.
const sameReadDepth = 64

// sameRead reports whether a and b, two readings of one value, are the
// same maps and arrays or hold the same values in the same types.
func sameRead(a, b any, depth int) bool {
	if depth > sameReadDepth {
		return false
	}
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		if reflect.ValueOf(x).UnsafePointer() == reflect.ValueOf(y).UnsafePointer() {
			return true
		}
		for k, xv := range x {
			if yv, found := y[k]; !found || !sameRead(xv, yv, depth+1) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		if len(x) == 0 || &x[0] == &y[0] {
			return true
		}
		for i := range x {
			if !sameRead(x[i], y[i], depth+1) {
				return false
			}
		}
		return true
	case nil, string, float64, bool, json.Number, JSONNull:
		return a == b
	}
	return false
}

// argRead is how far a value an expression names is read: a variable, a
// field or a path of fields.
type argRead uint8

const (
	// readWhole reads it at every depth (see readAll), as an operator or a
	// function that may look anywhere inside it needs.
	readWhole argRead = iota
	// readShape reads it as readTop does, for a path's next field step and
	// for a function that looks only at the value's own shape, as $count
	// does.
	readShape
	// readGiven leaves a variable's value as the caller gave it, for a
	// custom function, which takes the caller's values as they are.
	readGiven
)

// argReadOf returns how far the arguments of a call to fn are read.
func argReadOf(fn any, env *Environment) argRead {
	if !env.readsGo() {
		return readWhole
	}
	switch f := fn.(type) {
	case EnvAwareBuiltin:
		// Every builtin is a *SignedBuiltin: this is a function of the
		// host's, such as a custom function.
		return readGiven
	case *SignedBuiltin:
		if f.ShapeArgs {
			return readShape
		}
	}
	return readWhole
}

// readsGo reports whether the evaluation reads the caller's Go values (see
// ReadGoValues).
func (e *Environment) readsGo() bool {
	return e != nil && e.goValues
}

// readAll returns v, a value the expression read from the input or a
// variable, in the shapes the evaluator reads, at every depth (see
// ConvertGoInput). The evaluator's operators and functions take a value's
// shape for granted, so every value reaching them passes through here: the
// result of a path, a variable, a wildcard. Only between the field steps of
// a path is a value left as readTop returns it, since a field step reads
// one field of each object and never looks at the rest. It is a no-op
// unless the evaluation reads Go values.
func (e *Environment) readAll(v any) any {
	if isScalar(v) {
		return v
	}
	return e.readCompound(v)
}

// readCompound is readAll for a value that is not a scalar, kept out of
// line so that readAll's check of a scalar is inlined.
//
//go:noinline
func (e *Environment) readCompound(v any) any {
	if !e.readsGo() {
		return v
	}
	return e.convertAll(v)
}

// ReadGoValue is readAll for a value read outside this package: the
// evaluation's input, and what a builtin reads of an argument or of the
// context value it is called with, which a step may have left as readTop
// returns it.
func (e *Environment) ReadGoValue(v any) any { return e.readAll(v) }

// ReadGoShape is readTop for a builtin that hands the value on unread (see
// ApplyUnread).
func (e *Environment) ReadGoShape(v any) any { return e.readTop(v) }

// TakesUnread reports whether fn can be called through ApplyUnread: a
// lambda that binds its arguments as they are, in an evaluation that reads
// Go values. One with a signature checks their types first, and maxParams
// leaves out a parameter the caller would rather read once for every call.
func (e *Environment) TakesUnread(fn any, maxParams int) bool {
	f, ok := fn.(*Lambda)
	return ok && f.Signature == nil && !f.Thunk && len(f.Params) <= maxParams && e.readsGo()
}

// ApplyUnread is ApplyFunction for a lambda TakesUnread accepts, whose
// args are as readTop returns them: an array's items, say, not yet read at
// every depth. The lambda reads each parameter where its body does, as an
// evaluation reads a variable it was given, so a body that takes one field
// of an item never looks at the rest of it.
func ApplyUnread(fn any, args []any, env *Environment) (any, error) {
	c := env.callCounter()
	c.flags |= unreadArgs
	v, err := ApplyFunction(fn, args, env)
	c.flags &^= unreadArgs
	return v, err
}

// TakeUnreadResult reports whether the caller of the builtin being called
// reads its result only as readTop does, a next field step or $count,
// say, so that the builtin may return an argument's items as it took them
// (see SignedBuiltin.UnreadResult). The builtin asks once, before it calls
// any other function, which would otherwise take the answer for its own.
func (e *Environment) TakeUnreadResult() bool {
	if !e.readsGo() {
		return false
	}
	c := e.callCounter()
	unread := c.flags&unreadResult != 0
	c.flags &^= unreadResult
	return unread
}

// ReadGoResult returns v, the result of a custom function called with args
// and focus, as readAll does, or as readTop does when the call's own caller
// reads no further (see evalFunctionSequence). It is read anew even when
// it is a value read before: the function may return its own map again
// with other contents. It may also have changed any value it was passed,
// so unless readOnly says it changes none, or all were numbers, strings
// and bools, what was read before it ran is read again. An evaluation of
// decoded JSON takes the result as it is: a lambda an evaluation of Go
// values returned reads them in its own body (see evalLambdaBody).
func (e *Environment) ReadGoResult(v any, args []any, focus any, readOnly bool) any {
	if !e.readsGo() {
		return v
	}
	o := e.GoOrigins()
	if o != nil && !readOnly && (changeable(focus) || slices.ContainsFunc(args, changeable)) {
		o.changes++
	}
	if isScalar(v) {
		return v
	}
	if o != nil {
		o.forget(v)
	}
	if e.callCounter().flags&unreadResult != 0 {
		// The caller hands the result on, or reads only its shape.
		return e.readTop(v)
	}
	return e.convertAll(v)
}

// changeable reports whether a function passed v can change what the
// caller holds: not a number, string or bool, whatever its type, which it
// receives a copy of.
func changeable(v any) bool {
	if isScalar(v) {
		return false
	}
	switch k := reflect.TypeOf(v).Kind(); {
	case k >= reflect.Bool && k <= reflect.Complex128, k == reflect.String:
		return false
	}
	return true
}

// forget marks what reading v gave as read before the latest change, so
// that it is read again.
func (o *GoOrigins) forget(v any) {
	if key, ok := convKeyOf(v); ok {
		if was, seen := o.read[key]; seen {
			was.at, was.clean = o.changes-1, false
			o.read[key] = was
		}
		return
	}
	if items, ok := v.([]map[string]any); ok {
		key := typedKey{p: unsafe.Pointer(unsafe.SliceData(items)), n: len(items)}
		if was, seen := o.items[key]; seen {
			was.at = o.changes - 1
			o.items[key] = was
		}
	}
	if !convertible(v) {
		return
	}
	if key, ok := readKeyOf(v); ok {
		if was, seen := o.typed[key]; seen {
			was.at = o.changes - 1
			o.typed[key] = was
		}
	}
}

// readTop returns v with its own shape one the evaluator reads: an object,
// an array or a scalar as it is, whatever it holds, and any other value
// converted at every depth. A field step reads its context and each value
// it finds through it.
func (e *Environment) readTop(v any) any {
	// The shapes decoded JSON has, kept few so that the check is inlined.
	switch v.(type) {
	case nil, string, float64, bool, map[string]any, []any:
		return v
	}
	return e.readOther(v)
}

// readOther is readTop without its inlined check of the shapes decoded
// JSON has.
func (e *Environment) readOther(v any) any {
	switch v.(type) {
	case nil, string, float64, bool, json.Number, JSONNull, map[string]any, []any, *OrderedMap,
		*Sequence, KeptArray, ConsArray, RawSequence:
		return v
	}
	if !e.readsGo() {
		return v
	}
	if items, ok := v.([]map[string]any); ok && len(items) > 0 {
		return e.readItems(items)
	}
	return e.convertTyped(v)
}

// readItems is readTop for the caller's []map[string]any: an array of its
// maps as they are, each read in turn by whatever reads it. Converting at
// every depth would walk every item of an array that a filter picks one
// from by one field.
func (e *Environment) readItems(items []map[string]any) any {
	origins := e.makeGoOrigins()
	key := typedKey{p: unsafe.Pointer(unsafe.SliceData(items)), n: len(items)}
	was, seen := origins.items[key]
	if seen && was.at == origins.changes {
		return was.out
	}
	made := make([]any, len(items))
	for i, item := range items {
		if item != nil { // a nil map is null
			made[i] = item
		}
	}
	madeBefore := len(origins.made)
	recordOrigin(origins, made, items)
	out := origins.reread(was, seen, made, madeBefore)
	if origins.items == nil {
		origins.items = make(map[typedKey]readPair)
	}
	origins.items[key] = readPair{out: out, at: origins.changes}
	return out
}

// convertAll is readAll for a value that is not a scalar.
func (e *Environment) convertAll(v any) any {
	switch t := v.(type) {
	case *Sequence:
		items, changed := e.convertItems(t.Values)
		if !changed {
			return v
		}
		seq := *t
		seq.Values = items
		return &seq
	case KeptArray:
		if items, changed := e.convertItems(t); changed {
			return KeptArray(items)
		}
		return v
	case ConsArray:
		if items, changed := e.convertItems(t); changed {
			return ConsArray(items)
		}
		return v
	case RawSequence:
		if items, changed := e.convertItems(t); changed {
			return RawSequence(items)
		}
		return v
	case map[string]any, []any, *OrderedMap:
		return e.convertShaped(v)
	case BuiltinFunction, EnvAwareBuiltin, *Lambda, *SignedBuiltin, *RegexLiteral:
		// A function, as every callee looked up by name is.
		return v
	}
	return e.convertTyped(v)
}

// convertItems returns the items of one of the evaluator's own arrays, each
// as readAll returns it, copying the array once an item changes.
func (e *Environment) convertItems(items []any) (out []any, changed bool) {
	for i, item := range items {
		if isScalar(item) {
			continue
		}
		conv := e.convertAll(item)
		if !changed && unconverted(conv, item) {
			continue
		}
		if !changed {
			out, changed = slices.Clone(items), true
		}
		out[i] = conv
	}
	if !changed {
		return items, false
	}
	return out, true
}

// unconverted reports whether conv is v itself, as a conversion returns a
// value that needed nothing.
func unconverted(conv, v any) bool {
	if kc, ok := convKeyOf(conv); ok {
		kv, isKey := convKeyOf(v)
		return isKey && kc == kv
	}
	return reflect.TypeOf(conv) == reflect.TypeOf(v) && interfaceData(conv) == interfaceData(v)
}

// convertShaped is readAll for a map, array or object in the evaluator's
// shapes, which may hold values that are not.
func (e *Environment) convertShaped(v any) any {
	if arr, isArr := v.([]any); isArr && len(arr) <= rememberFlatAfter && !slices.ContainsFunc(arr, isCompoundOrTyped) {
		// A short list of scalars, as a path over an array builds: there
		// is nothing to convert and nothing worth remembering.
		return v
	}
	key, keyed := convKeyOf(v)
	origins := e.GoOrigins()
	var was readPair
	var seen bool
	if keyed && origins != nil {
		if was, seen = origins.read[key]; seen && (was.clean || was.at == origins.changes) {
			return was.out
		}
	}
	var read map[convKey]readPair
	if origins != nil {
		read = origins.read
	}
	visited, needs := checkConvertRead(v, read)
	if !needs {
		if keyed && (seen || visited > rememberCleanAfter && !flatUpTo(v, rememberFlatAfter)) {
			e.makeGoOrigins().remember(key, v, true)
		}
		return v
	}
	origins = e.makeGoOrigins()
	madeBefore := len(origins.made)
	out := origins.reread(was, seen, convertGoInput(v, origins), madeBefore)
	if keyed {
		origins.remember(key, out, false)
	}
	return out
}

// isCompoundOrTyped reports whether v is anything but one of the
// evaluator's scalars.
func isCompoundOrTyped(v any) bool { return !isScalar(v) }

// remember records out as what reading the map or array at key gives,
// clean when that is the value itself.
func (o *GoOrigins) remember(key convKey, out any, clean bool) {
	if o.read == nil {
		o.read = make(map[convKey]readPair)
	}
	o.read[key] = readPair{out: out, at: o.changes, clean: clean}
}

// convertTyped is readAll for a value that is not in the evaluator's
// shapes: one of the caller's Go types, converted, or a value with no JSON
// form or of the evaluator's own, left as it is.
func (e *Environment) convertTyped(v any) any {
	if !convertible(v) {
		return v
	}
	key, keyed := readKeyOf(v)
	origins := e.makeGoOrigins()
	var was readPair
	var seen bool
	if keyed {
		if was, seen = origins.typed[key]; seen && was.at == origins.changes {
			return was.out
		}
	}
	madeBefore := len(origins.made)
	out := origins.reread(was, seen, convertGoInput(v, origins), madeBefore)
	if out == nil {
		// A nil pointer, slice or map: JSON's null, not a missing value.
		return Null
	}
	if keyed {
		if origins.typed == nil {
			origins.typed = make(map[typedKey]readPair)
		}
		origins.typed[key] = readPair{orig: v, out: out, at: origins.changes}
	}
	return out
}

// readKeyOf returns the key that identifies v, a value of one of the
// caller's types, or false when v has no identity worth remembering: a
// number, string or bool, or an empty value.
func readKeyOf(v any) (typedKey, bool) {
	rv := reflect.ValueOf(v)
	//nolint:exhaustive // the kinds that hold other values
	switch rv.Kind() {
	case reflect.Slice:
		return typedKey{p: rv.UnsafePointer(), n: rv.Len(), t: rv.Type()}, rv.Len() > 0
	case reflect.Map, reflect.Pointer:
		return typedKey{p: rv.UnsafePointer(), n: -1, t: rv.Type()}, !rv.IsNil()
	case reflect.Struct, reflect.Array:
		// The interface holds a pointer to its own copy of the value.
		return typedKey{p: interfaceData(v), n: -2, t: rv.Type()}, rv.Type().Size() > 0
	}
	return typedKey{}, false
}
