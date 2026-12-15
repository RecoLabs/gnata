package evaluator

import (
	"encoding"
	"encoding/base64"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unsafe"
)

// ConvertGoInput returns v in the shapes the evaluator reads: objects as
// map[string]any, arrays as []any, numbers as float64 or json.Number, and
// strings, booleans and nil as themselves. A value of another Go type that
// encoding/json can encode is converted to what decoding its JSON with
// UseNumber gives, as EvalBytes decodes it: a []map[string]any becomes a
// []any of maps, a map[string]string a map[string]any, an int a
// json.Number, and a struct or a json.Marshaler (time.Time,
// json.RawMessage) is encoded and decoded. A pointer is read as the value
// it points to. Values with no JSON form (functions, channels, structs that
// fail to encode) and the evaluator's own values are left as they are.
//
// When origins is not nil, each value the conversion makes is recorded in
// it with the caller's value it was made from, for GoOrigins.Restore.
//
// changed is false, and v is returned without allocating, when nothing
// needs converting. Otherwise v is copied only along the way to each
// converted value, so the caller's maps and slices are never modified and
// the parts of v that need nothing are shared with the result. Both walks
// use an explicit stack, so a deeply nested v cannot overflow the goroutine
// stack, and a map or array seen before is walked once, so a v that
// contains itself, or shares a subtree many times, is still walked in
// linear time.
func ConvertGoInput(v any, origins *GoOrigins) (out any, changed bool) {
	if !needsConvert(v) {
		return v, false
	}
	return convertGoInput(v, origins), true
}

// convertGoInput is ConvertGoInput for a v that needs converting.
func convertGoInput(v any, origins *GoOrigins) any {
	// The walk holds origins by value, so a caller's GoOrigins stays on
	// its stack when nothing needs converting.
	c := converter{recording: origins != nil}
	if origins != nil {
		c.origins = *origins
	}
	out := c.run(v)
	if origins != nil {
		*origins = c.origins
	}
	return out
}

// GoOrigins records, for each value a conversion made, the caller's value it
// was made from, so that an evaluation hands back the caller's values where
// an expression passes them through unchanged. It tells values apart by
// identity, as RegexMaps tells regexes: a map or array by where it lives,
// and a json.Number by where its bytes live, which is why every one a
// conversion makes has bytes of its own. Values with no identity, such as a
// bool or nil, are not recorded, and neither are strings: Go's string
// functions return their argument when they change nothing, so a string
// an expression computes, such as $lowercase of a lowercase one, can share
// the bytes of the one it was given. A named string type therefore comes
// back as a string. Its index is built on the first lookup that can find
// something, so an evaluation whose result cannot be one of the values
// made, such as a string, never builds it.
type GoOrigins struct {
	made  []originPair
	kinds uint8 // a bit per convKind in made
	index map[convKey]any

	// What the evaluation has read so far (see readAll), so a value read
	// again is not walked or converted again.
	read  map[convKey]readPair  // a map or array in the evaluator's shapes, to itself or its converted copy
	typed map[typedKey]readPair // any other value, to what it was converted to
	items map[typedKey]readPair // a []map[string]any, to the array of its maps (see readItems)
	// changes counts the calls that may have changed the caller's values
	// (see ReadGoResult). What was read before the latest one is read
	// again, and kept when it reads the same (see reread).
	changes uint32
}

// originPair is a value a conversion made, by key, and the value it was
// made from.
type originPair struct {
	key  convKey
	orig any
}

// recordOrigin records in o that conv was made from orig. A later record
// for the same value wins.
func recordOrigin(o *GoOrigins, conv, orig any) {
	key, ok := convKeyOf(conv)
	if !ok {
		return
	}
	o.made = append(o.made, originPair{key: key, orig: orig})
	o.kinds |= 1 << key.kind
	if o.index != nil {
		o.index[key] = orig
	}
}

// Restore returns v with each value a conversion recorded in o, wherever
// it sits in v, replaced by the caller's value it was made from. The maps
// and arrays above a replaced value are copied rather than modified, and v
// is returned as it is when nothing in it was made by a conversion. o may
// be nil.
func (o *GoOrigins) Restore(v any) any {
	if o == nil || len(o.made) == 0 || !o.mayHold(v) {
		return v
	}
	if orig, ok := o.lookup(v); ok {
		return orig
	}
	if _, isSeq := v.(*Sequence); !isSeq && !isCompound(v) {
		return v
	}
	c := converter{restore: o}
	return c.run(v)
}

func (o *GoOrigins) lookup(v any) (any, bool) {
	key, ok := convKeyOf(v)
	if !ok || o == nil || o.kinds&(1<<key.kind) == 0 {
		return nil, false
	}
	if o.index == nil {
		o.index = make(map[convKey]any, len(o.made))
		for _, p := range o.made {
			o.index[p.key] = p.orig
		}
	}
	orig, ok := o.index[key]
	if !ok {
		return nil, false
	}
	// A conversion can be made from what an earlier one made, as a
	// stream's second expression converts what its first did: follow the
	// chain back to the caller's value.
	for range len(o.made) {
		k, isKey := convKeyOf(orig)
		if !isKey {
			break
		}
		prev, found := o.index[k]
		if !found {
			break
		}
		orig = prev
	}
	return orig, true
}

// mayHold reports whether v is, or may hold, a value o records.
func (o *GoOrigins) mayHold(v any) bool {
	switch t := v.(type) {
	case nil, bool, float64, string, JSONNull:
		return false
	case json.Number:
		return t != "" && o.kinds&(1<<keyNumber) != 0
	}
	return true
}

// convertSeenAfter is how many items needsConvert walks before it starts
// remembering the maps and arrays it has seen. Below it a value is checked
// without allocating; past it a value that contains itself or shares
// subtrees still ends.
const convertSeenAfter = 1 << 16

// checkItem is one entry of needsConvert's stack: a value to check, or an
// array whose items from next on are still to check. Arrays are walked in
// place rather than pushed item by item, so a long one doesn't grow the
// stack.
type checkItem struct {
	v    any
	arr  []any
	next int
}

// needsConvert reports whether v holds a value ConvertGoInput converts.
func needsConvert(v any) bool {
	_, needs := checkConvert(v)
	return needs
}

// checkConvert is needsConvert, also returning how many values it walked.
func checkConvert(v any) (visited int, needs bool) {
	return checkConvertRead(v, nil)
}

// checkConvertRead is checkConvert for an evaluation that has read the
// maps and arrays in read (see GoOrigins.read). Once past
// rememberCleanAfter values it skips one remembered to need no
// conversion: a value built level by level from arrays that share the
// level below, each read as it is built, would otherwise be walked again
// from the top at every level.
func checkConvertRead(v any, read map[convKey]readPair) (visited int, needs bool) {
	if isScalar(v) {
		return 0, false
	}
	var buf [16]checkItem
	stack := append(buf[:0], checkItem{v: v})
	var seen map[convKey]struct{}
	for len(stack) > 0 {
		top := &stack[len(stack)-1]
		var cur any
		if top.arr != nil {
			if top.next == len(top.arr) {
				stack = stack[:len(stack)-1]
				continue
			}
			cur = top.arr[top.next]
			top.next++
			if isScalar(cur) {
				continue
			}
		} else {
			cur = top.v
			stack = stack[:len(stack)-1]
		}
		switch t := cur.(type) {
		case map[string]any:
			if visited > rememberCleanAfter && read[convKey{p: reflect.ValueOf(t).UnsafePointer(), n: -1, kind: keyMap}].clean {
				continue
			}
			visited += len(t) + 1
			if visited > convertSeenAfter {
				var first bool
				if seen, first = firstVisit(seen, convKey{p: reflect.ValueOf(t).UnsafePointer(), n: -1, kind: keyMap}); !first {
					continue
				}
			}
			stack, visited = checkFields(t, stack, visited)
		case []any:
			if len(t) == 0 || visited > rememberCleanAfter && read[convKey{p: unsafe.Pointer(&t[0]), n: len(t), kind: keyArray}].clean {
				continue
			}
			visited += len(t) + 1
			if visited > convertSeenAfter {
				var first bool
				if seen, first = firstVisit(seen, convKey{p: unsafe.Pointer(&t[0]), n: len(t), kind: keyArray}); !first {
					continue
				}
			}
			stack = append(stack, checkItem{arr: t})
		case *OrderedMap:
			// Its values can be any Go values when the caller built it.
			visited += t.Len() + 1
			if visited > convertSeenAfter {
				var first bool
				if seen, first = firstVisit(seen, convKey{p: unsafe.Pointer(t), kind: keyObject}); !first {
					continue
				}
			}
			t.Range(func(_ string, child any) bool {
				if !isScalar(child) {
					stack = append(stack, checkItem{v: child})
				}
				return true
			})
		default:
			if convertible(cur) {
				return visited, true
			}
		}
	}
	return visited, false
}

// checkFields pushes onto stack the values of obj that checkConvertRead
// still has to walk, counting in visited the ones it need not: scalars are
// skipped and a map or array of scalars is counted where it is found.
func checkFields(obj map[string]any, stack []checkItem, visited int) (pushed []checkItem, counted int) {
	for _, child := range obj {
		if isScalar(child) {
			continue
		}
		if n, flat := holdsScalars(child); flat {
			visited += n + 1
			continue
		}
		stack = append(stack, checkItem{v: child})
	}
	return stack, visited
}

// holdsScalars reports whether v is a map or array of scalars only, and
// how many. checkConvert counts one where it finds it, so that an object
// of many small ones is walked without a stack entry for each.
func holdsScalars(v any) (n int, flat bool) {
	switch t := v.(type) {
	case map[string]any:
		for _, child := range t {
			if !isScalar(child) {
				return 0, false
			}
		}
		return len(t), true
	case []any:
		for _, child := range t {
			if !isScalar(child) {
				return 0, false
			}
		}
		return len(t), true
	}
	return 0, false
}

// firstVisit records key in seen, made when nil, reporting whether it is
// new.
func firstVisit(seen map[convKey]struct{}, key convKey) (map[convKey]struct{}, bool) {
	if seen == nil {
		seen = make(map[convKey]struct{})
	}
	if _, ok := seen[key]; ok {
		return seen, false
	}
	seen[key] = struct{}{}
	return seen, true
}

// convKey identifies a map[string]any (n is -1), []any or *OrderedMap by
// identity, and a json.Number by the address of its bytes: two
// []any sharing their backing array and length are the same array to a
// reader.
type convKey struct {
	p    unsafe.Pointer
	n    int
	kind convKind
}

type convKind uint8

const (
	keyMap convKind = iota + 1
	keyArray
	keyObject
	keyNumber
)

// convKeyOf returns v's key, or false for a value with no identity: a
// scalar other than a non-empty json.Number, a nil map, or an
// array with no backing array of its own.
func convKeyOf(v any) (convKey, bool) {
	switch t := v.(type) {
	case map[string]any:
		return convKey{p: reflect.ValueOf(t).UnsafePointer(), n: -1, kind: keyMap}, t != nil
	case []any:
		return convKey{p: unsafe.Pointer(unsafe.SliceData(t)), n: len(t), kind: keyArray}, cap(t) > 0
	case *OrderedMap:
		return convKey{p: unsafe.Pointer(t), kind: keyObject}, t != nil
	case json.Number:
		return convKey{p: unsafe.Pointer(unsafe.StringData(string(t))), n: len(t), kind: keyNumber}, t != ""
	}
	return convKey{}, false
}

// evaluatorPkg is this package's import path, whose values are the
// evaluator's own and never converted.
var evaluatorPkg = reflect.TypeFor[JSONNull]().PkgPath()

var (
	jsonMarshaler = reflect.TypeFor[json.Marshaler]()
	textMarshaler = reflect.TypeFor[encoding.TextMarshaler]()
)

// maxPointerDepth is how many pointers convertible follows to a value's
// type: more than any real type nests.
const maxPointerDepth = 16

// convertible reports whether v, which is not one of the evaluator's
// shapes, is a value ConvertGoInput converts.
func convertible(v any) bool {
	if _, ok := v.(addressed); ok {
		return true
	}
	t := reflect.TypeOf(v)
	// A pointer type can point to itself (type P *P), which has no JSON.
	for range maxPointerDepth {
		if t.Kind() != reflect.Pointer {
			break
		}
		t = t.Elem()
	}
	if t.Kind() == reflect.Pointer || t.PkgPath() == evaluatorPkg {
		return false
	}
	return !unsupportedJSONKind(t.Kind())
}

// converter is ConvertGoInput's copying walk, and GoOrigins.Restore's when
// restore is set. Each map or array it enters gets a frame, remembering
// where in its parent it sits and, once one of its items is replaced, the
// copy that holds the replacement.
type converter struct {
	frames    []convFrame
	stack     []convItem
	items     int              // items walked, which past convertSeenAfter turns on seen
	seen      map[convKey]int  // frame of each map or array entered once items is past it
	typed     map[typedKey]int // frame of the copy of each typed slice or map converted once items is past it
	aliases   []convItem       // later sightings of a map or array, by frame in v
	root      any
	recording bool
	origins   GoOrigins    // the conversions made, when recording
	pointed   []convOrigin // pointers followed, recorded once the walk ends
	restore   *GoOrigins   // the conversions Restore replaces
}

// convOrigin is a pointer orig at slot, which the walk read as made, the
// value it points to.
type convOrigin struct {
	slot convSlot
	orig any
	made any
}

// record records that conv was made from orig, when recording.
func (c *converter) record(conv, orig any) {
	if c.recording {
		recordOrigin(&c.origins, conv, orig)
	}
}

type convFrame struct {
	slot convSlot
	orig any // the map[string]any or []any as given
	out  any // its copy, nil until one of its items is replaced
}

// convSlot is where a value sits: item idx or key of frame parent,
// or the root when parent is -1.
type convSlot struct {
	parent int
	key    string
	idx    int
}

type convItem struct {
	slot  convSlot
	v     any
	frame int // for an alias, the frame of the map or array it repeats
}

func (c *converter) run(v any) any {
	c.root = v
	c.stack = append(c.stack, convItem{slot: convSlot{parent: -1}, v: v})
	for len(c.stack) > 0 {
		it := c.stack[len(c.stack)-1]
		c.stack = c.stack[:len(c.stack)-1]
		c.visit(it.slot, it.v, false)
	}
	// A map or array seen more than once was walked the first time only;
	// every later place it sits takes its copy. Setting one can copy maps
	// and arrays that other places repeat, so repeat until nothing changes.
	for changed := true; changed; {
		changed = false
		for _, a := range c.aliases {
			if out := c.frames[a.frame].out; out != nil && !sameIdentity(c.get(a.slot), out) {
				c.set(a.slot, out)
				changed = true
			}
		}
	}
	// What a pointer's slot finally holds is known only now: a map or array
	// it points to may since have been copied. The outermost pointer of a
	// slot is recorded last, so it is the one kept.
	for _, p := range c.pointed {
		final := c.get(p.slot)
		// The caller's own map or array, which the pointer led to, or one
		// converted once for every place it sits (see convertSeenAfter),
		// which may be without the pointer. A copy, which nothing else
		// holds, stands for the pointer.
		own := sameIdentity(final, p.made)
		if own || c.items > convertSeenAfter {
			switch shared := final.(type) {
			case map[string]any:
				final = maps.Clone(shared)
			case []any:
				final = slices.Clone(shared)
			default:
				if own {
					continue
				}
			}
			c.set(p.slot, final)
		}
		c.record(final, p.orig)
	}
	return c.root
}

// visit handles v, sitting at slot. owned marks a map or array made by a
// conversion, which can be written to in place.
func (c *converter) visit(slot convSlot, v any, owned bool) {
	if c.restore != nil {
		c.visitRestore(slot, v)
		return
	}
	switch t := v.(type) {
	case nil, bool, string, float64, json.Number:
	case map[string]any:
		f, ok := c.enter(slot, t, len(t), owned)
		if !ok {
			return
		}
		for k, child := range t {
			if isContainerOrConvertible(child) {
				c.stack = append(c.stack, convItem{slot: convSlot{parent: f, key: k}, v: child})
			}
		}
	case []any:
		f, ok := c.enter(slot, t, len(t), owned)
		if !ok {
			return
		}
		for i, child := range t {
			if isContainerOrConvertible(child) {
				c.stack = append(c.stack, convItem{slot: convSlot{parent: f, idx: i}, v: child})
			}
		}
	case *OrderedMap:
		f, ok := c.enter(slot, t, t.Len(), owned)
		if !ok {
			return
		}
		t.Range(func(k string, child any) bool {
			if isContainerOrConvertible(child) {
				c.stack = append(c.stack, convItem{slot: convSlot{parent: f, key: k}, v: child})
			}
			return true
		})
	default:
		if !convertible(v) {
			return
		}
		// Past convertSeenAfter, a typed slice or map is converted once: a
		// later place it sits takes the same copy, so one that contains
		// itself, which the copies can't show, ends.
		key, memo := typedKey{}, c.items > convertSeenAfter
		if memo {
			key, memo = typedKeyOf(v)
		}
		if f, ok := c.typed[key]; memo && ok {
			c.aliases = append(c.aliases, convItem{slot: slot, frame: f})
			return
		}
		frames := len(c.frames)
		out, next := convertValue(v)
		c.set(slot, out)
		if next != convDone {
			c.visit(slot, out, next == convFresh)
		}
		if memo && next == convFresh && len(c.frames) > frames {
			if c.typed == nil {
				c.typed = make(map[typedKey]int)
			}
			c.typed[key] = frames
		}
		switch {
		case !c.recording:
		case next == convAgain:
			c.pointed = append(c.pointed, convOrigin{slot: slot, orig: v, made: out})
		default:
			// out is in place for good: a map or array it made is filled
			// in place.
			c.record(out, origOf(v))
		}
	}
}

// typedKey identifies a caller's slice or map of a type other than the
// evaluator's by where it lives, its length and its type.
type typedKey struct {
	p unsafe.Pointer
	n int
	t reflect.Type
}

// typedKeyOf returns v's key, or false when v is not a non-empty slice or
// map.
func typedKeyOf(v any) (typedKey, bool) {
	rv := reflect.ValueOf(v)
	//nolint:exhaustive // only slices and maps can contain themselves without a pointer
	switch rv.Kind() {
	case reflect.Slice:
		return typedKey{p: rv.UnsafePointer(), n: rv.Len(), t: rv.Type()}, rv.Len() > 0
	case reflect.Map:
		return typedKey{p: rv.UnsafePointer(), n: -1, t: rv.Type()}, rv.Len() > 0
	}
	return typedKey{}, false
}

// visitRestore handles v, sitting at slot, for Restore.
func (c *converter) visitRestore(slot convSlot, v any) {
	if orig, ok := c.restore.lookup(v); ok {
		c.set(slot, orig)
		return
	}
	switch t := v.(type) {
	case map[string]any:
		if f, ok := c.enter(slot, t, len(t), false); ok {
			for k, child := range t {
				c.pushRestore(convSlot{parent: f, key: k}, child)
			}
		}
	case *OrderedMap:
		if f, ok := c.enter(slot, t, t.Len(), false); ok {
			t.Range(func(k string, child any) bool {
				c.pushRestore(convSlot{parent: f, key: k}, child)
				return true
			})
		}
	default:
		// A custom function's argument can be one of the evaluator's own
		// sequences or arrays, which a copy turns into a plain array.
		arr, ok := AsArray(CollapseSequences(v))
		if !ok {
			return
		}
		if f, ok := c.enter(slot, arr, len(arr), false); ok {
			for i, child := range arr {
				c.pushRestore(convSlot{parent: f, idx: i}, child)
			}
		}
	}
}

func (c *converter) pushRestore(slot convSlot, v any) {
	if c.restore.mayHold(v) {
		c.stack = append(c.stack, convItem{slot: slot, v: v})
	}
}

func isContainerOrConvertible(v any) bool {
	switch t := v.(type) {
	case nil, bool, string, float64, json.Number, JSONNull:
		return false
	case map[string]any:
		return len(t) > 0
	case []any:
		return len(t) > 0
	case *OrderedMap:
		return t.Len() > 0
	}
	return convertible(v)
}

// enter gives the non-empty map or array v at slot a frame, returning it,
// or records slot as another place v sits when v has one already.
func (c *converter) enter(slot convSlot, v any, n int, owned bool) (int, bool) {
	if n == 0 {
		return 0, false
	}
	f := len(c.frames)
	// A small value is walked without remembering what it holds: a
	// subtree it shares is then converted once per place it sits. Past
	// convertSeenAfter items each map and array is walked once, so a
	// value that contains itself ends.
	if c.items += n + 1; c.items > convertSeenAfter {
		if c.seen == nil {
			c.seen = make(map[convKey]int)
		}
		key, _ := convKeyOf(v)
		if prev, ok := c.seen[key]; ok {
			c.aliases = append(c.aliases, convItem{slot: slot, frame: prev})
			return 0, false
		}
		c.seen[key] = f
	}
	frame := convFrame{slot: slot, orig: v}
	if owned {
		frame.out = v
	}
	c.frames = append(c.frames, frame)
	return f, true
}

// sameIdentity reports whether a and b are the same map, array or
// json.Number, by identity. Maps cannot be compared with ==.
func sameIdentity(a, b any) bool {
	ka, ok := convKeyOf(a)
	if !ok {
		return false
	}
	kb, ok := convKeyOf(b)
	return ok && ka == kb
}

func (c *converter) get(s convSlot) any {
	if s.parent < 0 {
		return c.root
	}
	f := &c.frames[s.parent]
	src := f.out
	if src == nil {
		src = f.orig
	}
	switch src := src.(type) {
	case map[string]any:
		return src[s.key]
	case *OrderedMap:
		v, _ := src.Get(s.key)
		return v
	}
	return src.([]any)[s.idx]
}

// set puts v at slot, first copying the maps and arrays above it that
// hold no copy yet.
func (c *converter) set(s convSlot, v any) {
	if s.parent >= 0 {
		c.materialize(s.parent)
	}
	c.place(s, v)
}

// place puts v at slot, whose map or array already holds a copy.
func (c *converter) place(s convSlot, v any) {
	if s.parent < 0 {
		c.root = v
		return
	}
	switch out := c.frames[s.parent].out.(type) {
	case map[string]any:
		out[s.key] = v
	case *OrderedMap:
		out.Set(s.key, v)
	case []any:
		out[s.idx] = v
	}
}

// materialize gives frame f, and each frame above it that has none, a
// copy of its map or array, each linked into its parent's copy.
func (c *converter) materialize(f int) {
	var chain []int
	for ; f >= 0 && c.frames[f].out == nil; f = c.frames[f].slot.parent {
		chain = append(chain, f)
	}
	for _, c0 := range slices.Backward(chain) {
		frame := &c.frames[c0]
		switch orig := frame.orig.(type) {
		case map[string]any:
			out := make(map[string]any, len(orig))
			maps.Copy(out, orig)
			frame.out = out
		case *OrderedMap:
			frame.out = copyOrderedMap(orig)
		case []any:
			frame.out = append([]any(nil), orig...)
		}
		c.record(frame.out, frame.orig)
		c.place(frame.slot, frame.out)
	}
}

// copyOrderedMap returns a copy of m.
func copyOrderedMap(m *OrderedMap) *OrderedMap {
	out := NewOrderedMapWithCapacity(m.Len())
	m.Range(func(k string, v any) bool {
		out.Set(k, v)
		return true
	})
	return out
}

// convNext says what the walk does with a value convertValue returns.
type convNext uint8

const (
	convDone  convNext = iota // in the evaluator's shapes throughout
	convFresh                 // a new map or array whose items still need walking
	convAgain                 // a value of the caller's, walked as any other
)

// convertValue converts one value that is not in the evaluator's shapes,
// one level deep: a slice or map becomes a []any or map[string]any of its
// items as they are, which the walk then converts in turn, and a pointer
// the value it points to.
func convertValue(v any) (out any, next convNext) {
	// The common Go types first, without reflection.
	switch t := v.(type) {
	case addressed:
		if out, ok := encodeJSON(t.v.Addr().Interface()); ok {
			return out, convDone
		}
		return t.v.Interface(), convDone
	case []map[string]any:
		if t == nil {
			return nil, convDone
		}
		arr := newArray(len(t))
		for i, m := range t {
			if m != nil {
				arr[i] = m
			}
		}
		return arr, convFresh
	case []string:
		if t == nil {
			return nil, convDone
		}
		arr := newArray(len(t))
		for i, s := range t {
			arr[i] = s
		}
		return arr, convDone
	case map[string]string:
		if t == nil {
			return nil, convDone
		}
		m := make(map[string]any, len(t))
		for k, s := range t {
			m[k] = s
		}
		return m, convDone
	case int:
		return intNumber(int64(t)), convDone
	case int64:
		return intNumber(t), convDone
	}
	return convertReflect(reflect.ValueOf(v))
}

// convertReflect is convertValue for any other type, following what
// encoding/json does with it.
func convertReflect(rv reflect.Value) (out any, next convNext) {
	rt := rv.Type()
	if rt.Implements(jsonMarshaler) || rt.Implements(textMarshaler) {
		return viaJSON(rv.Interface())
	}
	//nolint:exhaustive // structs, maps with keys other than strings and the rest are encoded as JSON
	switch rv.Kind() {
	case reflect.Bool:
		return rv.Bool(), convDone
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return intNumber(rv.Int()), convDone
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		var buf [20]byte
		return json.Number(ownString(strconv.AppendUint(buf[:0], rv.Uint(), 10))), convDone
	case reflect.Float32:
		return floatNumber(rv.Float(), 32), convDone
	case reflect.Float64:
		return floatNumber(rv.Float(), 64), convDone
	case reflect.String:
		return rv.String(), convDone
	case reflect.Pointer:
		return followPointer(rv)
	case reflect.Slice:
		if rv.IsNil() {
			return nil, convDone
		}
		if elem := reflect.PointerTo(rt.Elem()); rt.Elem().Kind() == reflect.Uint8 &&
			!elem.Implements(jsonMarshaler) && !elem.Implements(textMarshaler) {
			// A []byte is a base64 string in JSON.
			return base64.StdEncoding.EncodeToString(rv.Bytes()), convDone
		}
		return sliceItems(rv), convFresh
	case reflect.Array:
		return sliceItems(rv), convFresh
	case reflect.Map:
		if rv.IsNil() {
			return nil, convDone
		}
		if rt.Key().Kind() != reflect.String {
			return viaJSON(rv.Interface())
		}
		m := make(map[string]any, rv.Len())
		for iter := rv.MapRange(); iter.Next(); {
			m[iter.Key().String()] = iter.Value().Interface()
		}
		return m, convFresh
	}
	return viaJSON(rv.Interface())
}

// newArray returns an array of n items with a backing array of its own,
// even when empty, so GoOrigins can tell it apart.
func newArray(n int) []any {
	return make([]any, n, max(n, 1))
}

// sliceItems returns the items of the slice or array rv. The items of a
// slice are addressable, so encoding/json encodes them through their
// address; an item that a copy would encode differently is given as an
// addressed.
func sliceItems(rv reflect.Value) []any {
	arr := newArray(rv.Len())
	byAddr := rv.Kind() == reflect.Slice && encodedByAddr(rv.Type().Elem())
	for i := range arr {
		if byAddr {
			arr[i] = addressed{v: rv.Index(i)}
			continue
		}
		arr[i] = rv.Index(i).Interface()
	}
	return arr
}

// addressed is an addressable slice item, converted through its address as
// encoding/json encodes it, so that its pointer-receiver MarshalJSON or
// MarshalText, and those of its fields, run. The value it is made from is
// the item.
type addressed struct{ v reflect.Value }

// origOf returns the caller's value v stands for.
func origOf(v any) any {
	if a, ok := v.(addressed); ok {
		return a.v.Interface()
	}
	return v
}

// encodedByAddr reports whether encoding/json may encode an addressable t
// differently from a copy of it: a struct or array, whose fields or items
// may have pointer-receiver marshalers, or a type whose pointer has one.
func encodedByAddr(t reflect.Type) bool {
	//nolint:exhaustive // other kinds hold no fields or items of their own
	switch t.Kind() {
	case reflect.Struct, reflect.Array:
		return true
	}
	if t.Implements(jsonMarshaler) || t.Implements(textMarshaler) {
		return false
	}
	p := reflect.PointerTo(t)
	return p.Implements(jsonMarshaler) || p.Implements(textMarshaler)
}

// startDetectingCyclesAfter is how many pointers in a row followPointer
// follows before it checks for a chain that leads back to itself, as
// encoding/json does.
// https://cs.opensource.google/go/go/+/refs/tags/go1.26.0:src/encoding/json/encode.go;l=297
const startDetectingCyclesAfter = 1000

// followPointer converts the non-nil or nil pointer rv as encoding/json
// encodes it. A pointer to a struct or an array is encoded through the
// pointer, which keeps the pointer-receiver marshalers of its fields and
// items. Any other is followed, through pointers and interfaces in a row,
// to the value it leads to, which the walk then converts. A chain that
// leads back to itself has no JSON form, so the pointer stays as it is.
func followPointer(rv reflect.Value) (any, convNext) {
	orig := rv.Interface()
	var seen map[unsafe.Pointer]struct{}
	for hops := 0; ; hops++ {
		if rv.IsNil() {
			return nil, convDone
		}
		if rt := rv.Type(); rt.Implements(jsonMarshaler) || rt.Implements(textMarshaler) {
			return viaJSON(rv.Interface())
		}
		elem := rv.Elem()
		//nolint:exhaustive // any other value is converted as it is
		switch elem.Kind() {
		case reflect.Struct, reflect.Array:
			return viaJSON(rv.Interface())
		case reflect.Interface:
			if elem.IsNil() {
				return nil, convDone
			}
			elem = elem.Elem()
		}
		if elem.Kind() != reflect.Pointer {
			return elem.Interface(), convAgain
		}
		if hops >= startDetectingCyclesAfter {
			if seen == nil {
				seen = make(map[unsafe.Pointer]struct{})
			}
			if _, ok := seen[elem.UnsafePointer()]; ok {
				return orig, convDone
			}
			seen[elem.UnsafePointer()] = struct{}{}
		}
		rv = elem
	}
}

// intNumber returns i as the json.Number decoding its JSON gives, which
// keeps every digit and prints as the integer it is.
func intNumber(i int64) any {
	var buf [20]byte
	return json.Number(ownString(strconv.AppendInt(buf[:0], i, 10)))
}

// floatNumber returns f, a float of the given bits, as the json.Number
// decoding its JSON gives, written as encoding/json writes it: a float32's
// shortest form, so float32(0.1) is 0.1 rather than 0.10000000149011612.
// NaN and the infinities, which JSON cannot hold, stay float64.
func floatNumber(f float64, bits int) any {
	var buf [32]byte
	b, err := appendJSONFloat(buf[:0], f, bits)
	if err != nil {
		if bits == 32 {
			f, _ = strconv.ParseFloat(strconv.FormatFloat(f, 'g', -1, 32), 64)
		}
		return f
	}
	return json.Number(ownString(b))
}

// ownString returns b as a string whose bytes no other string shares, as
// GoOrigins needs to tell the strings a conversion makes apart.
func ownString(b []byte) string {
	return strings.Clone(unsafe.String(unsafe.SliceData(b), len(b)))
}

// viaJSON converts v with encodeJSON, or returns v as it is when it has no
// JSON form.
func viaJSON(v any) (any, convNext) {
	if out, ok := encodeJSON(v); ok {
		return out, convDone
	}
	return v, convDone
}

// encodeJSON converts v by encoding it with encoding/json and decoding the
// result as EvalBytes does, so a struct's fields keep their order. ok is
// false when v has no JSON form.
func encodeJSON(v any) (out any, ok bool) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, false
	}
	if out, err = DecodeJSON(b); err != nil {
		return nil, false
	}
	if n, isNumber := out.(json.Number); isNumber {
		out = json.Number(strings.Clone(string(n)))
	}
	return out, true
}
