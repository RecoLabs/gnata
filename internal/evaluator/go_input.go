package evaluator

import (
	"bytes"
	"encoding"
	"encoding/base64"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strconv"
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
// changed is false, and v is returned without allocating, when nothing
// needs converting. Otherwise v is copied only along the way to each
// converted value, so the caller's maps and slices are never modified and
// the parts of v that need nothing are shared with the result. Both walks
// use an explicit stack, so a deeply nested v cannot overflow the goroutine
// stack, and a map or array seen before is walked once, so a v that
// contains itself, or shares a subtree many times, is still walked in
// linear time.
func ConvertGoInput(v any) (out any, changed bool) {
	if !needsConvert(v) {
		return v, false
	}
	var c converter
	return c.run(v), true
}

// ConvertGoVars returns vars with each value converted by ConvertGoInput,
// or vars itself when none needs converting.
func ConvertGoVars(vars map[string]any) map[string]any {
	var out map[string]any
	for k, v := range vars {
		conv, changed := ConvertGoInput(v)
		if !changed {
			continue
		}
		if out == nil {
			out = maps.Clone(vars)
		}
		out[k] = conv
	}
	if out == nil {
		return vars
	}
	return out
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
	if isJSONScalar(v) {
		return false
	}
	var buf [16]checkItem
	stack := append(buf[:0], checkItem{v: v})
	var seen map[convKey]struct{}
	visited := 0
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
			if isJSONScalar(cur) {
				continue
			}
		} else {
			cur = top.v
			stack = stack[:len(stack)-1]
		}
		switch t := cur.(type) {
		case map[string]any:
			visited += len(t) + 1
			if visited > convertSeenAfter {
				var first bool
				if seen, first = firstVisit(seen, convKey{p: reflect.ValueOf(t).UnsafePointer(), n: -1}); !first {
					continue
				}
			}
			for _, child := range t {
				if !isJSONScalar(child) {
					stack = append(stack, checkItem{v: child})
				}
			}
		case []any:
			if len(t) == 0 {
				continue
			}
			visited += len(t) + 1
			if visited > convertSeenAfter {
				var first bool
				if seen, first = firstVisit(seen, convKey{p: unsafe.Pointer(&t[0]), n: len(t)}); !first {
					continue
				}
			}
			stack = append(stack, checkItem{arr: t})
		case *OrderedMap:
			// Decoded or built by the evaluator: nothing to convert.
		default:
			if convertible(cur) {
				return true
			}
		}
	}
	return false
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

func isJSONScalar(v any) bool {
	switch v.(type) {
	case nil, bool, string, float64, json.Number:
		return true
	}
	return false
}

// convKey identifies a non-empty map[string]any (n is -1) or []any: two
// []any sharing their first item and length are the same array to a reader.
type convKey struct {
	p unsafe.Pointer
	n int
}

func convKeyOf(v any) convKey {
	switch t := v.(type) {
	case map[string]any:
		return convKey{p: reflect.ValueOf(t).UnsafePointer(), n: -1}
	case []any:
		return convKey{p: unsafe.Pointer(&t[0]), n: len(t)}
	}
	return convKey{}
}

// evaluatorPkg is this package's import path, whose values are the
// evaluator's own and never converted.
var evaluatorPkg = reflect.TypeFor[JSONNull]().PkgPath()

var (
	jsonMarshaler = reflect.TypeFor[json.Marshaler]()
	textMarshaler = reflect.TypeFor[encoding.TextMarshaler]()
)

// convertible reports whether v, which is not one of the evaluator's
// shapes, is a value ConvertGoInput converts.
func convertible(v any) bool {
	t := reflect.TypeOf(v)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.PkgPath() == evaluatorPkg {
		return false
	}
	k := t.Kind()
	return k != reflect.Func && k != reflect.Chan && k != reflect.Complex64 &&
		k != reflect.Complex128 && k != reflect.UnsafePointer
}

// converter is ConvertGoInput's copying walk. Each map or array it enters
// gets a frame, remembering where in its parent it sits and, once one of
// its items is replaced, the copy that holds the replacement.
type converter struct {
	frames  []convFrame
	stack   []convItem
	items   int             // items walked, which past convertSeenAfter turns on seen
	seen    map[convKey]int // frame of each map or array entered once items is past it
	aliases []convItem      // later sightings of a map or array, by frame in v
	root    any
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
			if out := c.frames[a.frame].out; out != nil && !sameContainer(c.get(a.slot), out) {
				c.set(a.slot, out)
				changed = true
			}
		}
	}
	return c.root
}

// visit handles v, sitting at slot. owned marks a map or array made by a
// conversion, which can be written to in place.
func (c *converter) visit(slot convSlot, v any, owned bool) {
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
	default:
		if !convertible(v) {
			return
		}
		out, next := convertValue(v)
		c.set(slot, out)
		if next != convDone {
			c.visit(slot, out, next == convFresh)
		}
	}
}

func isContainerOrConvertible(v any) bool {
	switch t := v.(type) {
	case nil, bool, string, float64, json.Number:
		return false
	case map[string]any:
		return len(t) > 0
	case []any:
		return len(t) > 0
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
		key := convKeyOf(v)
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

// sameContainer reports whether a and b are the same map or array. Maps
// cannot be compared with ==.
func sameContainer(a, b any) bool {
	switch a.(type) {
	case map[string]any, []any:
		return convKeyOf(a) == convKeyOf(b)
	}
	return false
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
	if m, ok := src.(map[string]any); ok {
		return m[s.key]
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
		case []any:
			frame.out = append([]any(nil), orig...)
		}
		c.place(frame.slot, frame.out)
	}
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
	case []map[string]any:
		if t == nil {
			return nil, convDone
		}
		arr := make([]any, len(t))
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
		arr := make([]any, len(t))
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
		return json.Number(strconv.FormatUint(rv.Uint(), 10)), convDone
	case reflect.Float32:
		// The float32's shortest decimal form, as encoding/json writes it:
		// float32(0.1) is 0.1, not 0.10000000149011612.
		f, _ := strconv.ParseFloat(strconv.FormatFloat(rv.Float(), 'g', -1, 32), 64)
		return f, convDone
	case reflect.Float64:
		return rv.Float(), convDone
	case reflect.String:
		return rv.String(), convDone
	case reflect.Pointer:
		if rv.IsNil() {
			return nil, convDone
		}
		return rv.Elem().Interface(), convAgain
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

func sliceItems(rv reflect.Value) []any {
	arr := make([]any, rv.Len())
	for i := range arr {
		arr[i] = rv.Index(i).Interface()
	}
	return arr
}

// intNumber returns i as the json.Number decoding its JSON gives, which
// keeps every digit and prints as the integer it is.
func intNumber(i int64) any {
	return json.Number(strconv.FormatInt(i, 10))
}

// viaJSON converts v by encoding it with encoding/json and decoding the
// result, or returns v as it is when it has no JSON form.
func viaJSON(v any) (any, convNext) {
	b, err := json.Marshal(v)
	if err != nil {
		return v, convDone
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var out any
	if err := d.Decode(&out); err != nil {
		return v, convDone
	}
	return out, convDone
}

// ReadTrie is the input fields an expression reads, from the root: each
// step names a field, and a step that ends a path reads its whole value.
type ReadTrie []ReadStep

// ReadStep is one field of a ReadTrie.
type ReadStep struct {
	Key  string
	End  bool     // a path ends here: the whole value is read
	Next ReadTrie // the fields read below, when End is false
}

// Add adds path to the trie.
func (t ReadTrie) Add(path []string) ReadTrie {
	if len(path) == 0 {
		return t
	}
	for i := range t {
		if t[i].Key != path[0] {
			continue
		}
		switch {
		case t[i].End:
		case len(path) == 1:
			t[i] = ReadStep{Key: path[0], End: true}
		default:
			t[i].Next = t[i].Next.Add(path[1:])
		}
		return t
	}
	step := ReadStep{Key: path[0], End: len(path) == 1}
	if !step.End {
		step.Next = ReadTrie(nil).Add(path[1:])
	}
	return append(t, step)
}

// maxAlongDepth bounds how deep ConvertGoInputAlong recurses, and
// maxAlongItems how many items it walks: past either, it converts the whole
// value with ConvertGoInput's explicit stack and memo instead, so a deeply
// nested value, or an array that contains itself, cannot overflow the
// stack or take exponential time.
const (
	maxAlongDepth = 512
	maxAlongItems = convertSeenAfter
)

// ConvertGoInputAlong is ConvertGoInput for an expression that reads only
// the fields in trie, mapping over arrays as a path does: each value a
// path ends at is converted whole, and the maps, arrays and other values on
// the way to it are converted too, but fields no path names are left as
// they are and never walked. trie must come from a ReferencedPaths that
// reports complete, under whose contract the evaluator then reads no value
// left unconverted.
func ConvertGoInputAlong(v any, trie ReadTrie) (out any, changed bool) {
	w := alongWalk{}
	out, changed = w.convert(v, trie, 0)
	if w.items > maxAlongItems {
		return ConvertGoInput(v)
	}
	return out, changed
}

// alongWalk is ConvertGoInputAlong's walk, counting the items it visits.
type alongWalk struct{ items int }

func (w *alongWalk) convert(v any, trie ReadTrie, depth int) (any, bool) {
	w.items++
	if w.items > maxAlongItems || depth > maxAlongDepth {
		w.items = maxAlongItems + 1 // give up: the caller converts it all
		return v, false
	}
	switch t := v.(type) {
	case nil, bool, string, float64, json.Number, *OrderedMap:
		return v, false
	case map[string]any:
		var out map[string]any
		for i := range trie {
			step := &trie[i]
			item, ok := t[step.Key]
			if !ok {
				continue
			}
			var conv any
			var changed bool
			if step.End {
				conv, changed = ConvertGoInput(item)
			} else {
				conv, changed = w.convert(item, step.Next, depth+1)
			}
			if !changed {
				continue
			}
			if out == nil {
				out = maps.Clone(t)
			}
			out[step.Key] = conv
		}
		if out == nil {
			return v, false
		}
		return out, true
	case []any:
		var out []any
		for i, item := range t {
			conv, changed := w.convert(item, trie, depth+1)
			if !changed {
				continue
			}
			if out == nil {
				out = slices.Clone(t)
			}
			out[i] = conv
		}
		if out == nil {
			return v, false
		}
		return out, true
	}
	if !convertible(v) {
		return v, false
	}
	// A Go value of another type: convert it one level, then carry on.
	conv, next := convertValue(v)
	if next == convDone {
		return conv, true
	}
	conv, _ = w.convert(conv, trie, depth+1)
	return conv, true
}
