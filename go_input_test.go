package gnata_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/recolabs/gnata"
)

// checkGoValues evaluates a conformance case on its input as Go values of
// other types (see typedGoValue), and requires the result of the same input
// as encoding/json decodes it.
func checkGoValues(t *testing.T, src string, expr *gnata.Expression, input json.RawMessage, bindings map[string]any) {
	t.Helper()
	if len(input) == 0 || strings.Contains(src, "$now") || strings.Contains(src, "$millis") || strings.Contains(src, "$random") {
		return
	}
	var decoded any
	if err := json.Unmarshal(input, &decoded); err != nil {
		return
	}
	typedBindings, _ := typedGoValue(bindings).(map[string]any)
	if typedBindings == nil {
		typedBindings = bindings
	}
	want, wantErr := expr.EvalWithVars(context.Background(), decoded, bindings)
	got, gotErr := expr.EvalWithVars(context.Background(), typedGoValue(decoded), typedBindings)
	switch {
	case (wantErr != nil) != (gotErr != nil):
		t.Errorf("Go values differ in error:\n  expr: %s\n  want: %v\n  got:  %v", src, wantErr, gotErr)
	case wantErr != nil:
		// The message may name the Go type of a number: compare codes.
		if code(wantErr) != code(gotErr) {
			t.Errorf("Go values differ in error:\n  expr: %s\n  want: %v\n  got:  %v", src, wantErr, gotErr)
		}
	case !sameJSON(want, got):
		t.Errorf("Go values differ in result:\n  expr: %s\n  want: %v\n  got:  %v", src, want, got)
	}
}

// sameJSON reports whether a and b, results that may hold the caller's Go
// values, are the same JSON, or the same values when either has no JSON.
func sameJSON(a, b any) bool {
	ja, errA := json.Marshal(gnata.NormalizeValue(a))
	jb, errB := json.Marshal(gnata.NormalizeValue(b))
	if errA != nil || errB != nil {
		return gnata.DeepEqual(a, b)
	}
	var va, vb any
	if json.Unmarshal(ja, &va) != nil || json.Unmarshal(jb, &vb) != nil {
		return false
	}
	return reflect.DeepEqual(va, vb)
}

func code(err error) string {
	c, _, _ := strings.Cut(err.Error(), ":")
	return c
}

// typedGoValue returns v, as encoding/json decodes JSON, with Go types a
// caller might use instead: an integer as an int, an array of strings, of
// integers or of objects as a []string, []int or []map[string]any, and an
// object of strings as a map[string]string.
func typedGoValue(v any) any {
	switch t := v.(type) {
	case float64:
		if t == math.Trunc(t) && math.Abs(t) <= 1<<53 && !math.Signbit(t) {
			return int(t)
		}
	case map[string]any:
		out := make(map[string]any, len(t))
		strs := make(map[string]string, len(t))
		for k, item := range t {
			out[k] = typedGoValue(item)
			if s, ok := item.(string); ok {
				strs[k] = s
			}
		}
		if len(t) > 0 && len(strs) == len(t) {
			return strs
		}
		return out
	case []any:
		return typedGoArray(t)
	}
	return v
}

func typedGoArray(arr []any) any {
	out := make([]any, len(arr))
	for i, item := range arr {
		out[i] = typedGoValue(item)
	}
	if len(arr) == 0 {
		return out
	}
	if strs, ok := allOf[string](out); ok {
		return strs
	}
	if ints, ok := allOf[int](out); ok {
		return ints
	}
	if objs, ok := allOf[map[string]any](out); ok {
		return objs
	}
	return out
}

func allOf[T any](items []any) ([]T, bool) {
	out := make([]T, len(items))
	for i, item := range items {
		v, ok := item.(T)
		if !ok {
			return nil, false
		}
		out[i] = v
	}
	return out, true
}

type goValuesPerson struct {
	ID        string    `json:"id"`
	FirstName string    `json:"first_name"`
	Tags      []string  `json:"tags,omitempty"`
	Joined    time.Time `json:"joined"`
	secret    string
}

type goValuesNamedMap map[string]any

type goValuesKey struct{ A, B int }

func (k goValuesKey) MarshalText() ([]byte, error) {
	return []byte(strconv.Itoa(k.A) + "-" + strconv.Itoa(k.B)), nil
}

type goValuesInner struct{ Deep string }

// goValuesDur has a pointer-receiver MarshalJSON, which encoding/json calls
// on an addressable value only, such as a slice item.
type goValuesDur struct{ D int }

func (*goValuesDur) MarshalJSON() ([]byte, error) { return []byte(`"dur"`), nil }

// goValuesHolder holds a big.Int, whose MarshalJSON has a pointer receiver.
type goValuesHolder struct {
	B big.Int `json:"b"`
}

func newGoValuesHolder(n int64) goValuesHolder {
	var h goValuesHolder
	h.B.SetInt64(n)
	return h
}

type goValuesOptions struct {
	Zeta string `json:"zeta"`
	goValuesInner
	Count int    `json:"count,string"`
	Skip  string `json:"-"`
	Alpha string `json:"alpha"`
}

// Eval reads Go values as their JSON, giving what EvalBytes gives on the
// value's JSON encoding, with variables too (#60).
func TestEvalGoValues(t *testing.T) { //nolint:funlen // TDT data
	joined := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	people := []map[string]any{{"id": "123", "first_name": "John"}, {"id": "456", "first_name": "Jane"}}
	testCases := []struct {
		desc string
		expr string
		data any
		vars map[string]any
		want string // the result as JSON
	}{
		{
			desc: "issue 60: filter a []map[string]any by a variable",
			expr: `$.people[id = $meta.person_id].first_name`,
			data: map[string]any{"people": people},
			vars: map[string]any{"meta": map[string]any{"person_id": "123"}},
			want: `"John"`,
		},
		{desc: "[]map[string]any", expr: `people.first_name`, data: map[string]any{"people": people}, want: `["John","Jane"]`},
		{desc: "count a []map[string]any", expr: `$count(people)`, data: map[string]any{"people": people}, want: `2`},
		{desc: "[]string", expr: `$count(a) & a[1]`, data: map[string]any{"a": []string{"x", "y"}}, want: `"2y"`},
		{desc: "[]int", expr: `$sum(a)`, data: map[string]any{"a": []int{1, 2, 3}}, want: `6`},
		{desc: "int", expr: `a + 1 = 2 and a = 1`, data: map[string]any{"a": 1}, want: `true`},
		{desc: "int is a number", expr: `$type(a)`, data: map[string]any{"a": int8(1)}, want: `"number"`},
		{desc: "int64 beyond float64 keeps its digits", expr: `a`, data: map[string]any{"a": int64(1<<62 + 1)}, want: `4611686018427387905`},
		{desc: "uint64", expr: `a`, data: map[string]any{"a": uint64(math.MaxUint64)}, want: `18446744073709551615`},
		{desc: "float32 as JSON writes it", expr: `a`, data: map[string]any{"a": float32(0.1)}, want: `0.1`},
		{desc: "map[string]string", expr: `a.b`, data: map[string]any{"a": map[string]string{"b": "x"}}, want: `"x"`},
		{desc: "map[string]int", expr: `$sum(*.*)`, data: map[string]any{"a": map[string]int{"b": 1, "c": 2}}, want: `3`},
		{desc: "map with int keys", expr: "a.`1`", data: map[string]any{"a": map[int]string{1: "x"}}, want: `"x"`},
		{desc: "named map type", expr: `a.b`, data: map[string]any{"a": goValuesNamedMap{"b": 2}}, want: `2`},
		{desc: "array", expr: `a[1]`, data: map[string]any{"a": [2]any{1, "y"}}, want: `"y"`},
		{desc: "[]byte is base64", expr: `a`, data: map[string]any{"a": []byte("hi")}, want: `"aGk="`},
		{desc: "json.RawMessage", expr: `a.b[1]`, data: map[string]any{"a": json.RawMessage(`{"b":[1,2]}`)}, want: `2`},
		{desc: "pointer-receiver MarshalJSON of a slice item", expr: `a[0]`, data: map[string]any{"a": []goValuesDur{{D: 1}}}, want: `"dur"`},
		{
			desc: "pointer-receiver MarshalJSON of a field behind a pointer",
			expr: `b`,
			data: func() any { h := newGoValuesHolder(42); return &h }(),
			want: `42`,
		},
		{
			desc: "pointer-receiver MarshalJSON of a field of a slice item",
			expr: `a[0].b`,
			data: map[string]any{"a": []goValuesHolder{newGoValuesHolder(7)}},
			want: `7`,
		},
		{
			desc: "Go values in an OrderedMap",
			expr: `n = 5 and $count(tags) = 2`,
			data: func() any {
				om := gnata.NewOrderedMap()
				om.Set("n", 5)
				om.Set("tags", []string{"a", "b"})
				return om
			}(),
			want: `true`,
		},
		{
			desc: "struct with tags",
			expr: `p.first_name & " " & p.joined & " " & $string($exists(p.tags)) & " " & $string($exists(p.secret))`,
			data: map[string]any{"p": goValuesPerson{ID: "1", FirstName: "Ann", Joined: joined, secret: "s"}},
			want: `"Ann 2026-01-02T03:04:05Z false false"`,
		},
		{
			desc: "pointer to struct",
			expr: `p.tags`,
			data: map[string]any{"p": &goValuesPerson{Tags: []string{"a", "b"}}},
			want: `["a","b"]`,
		},
		{
			desc: "struct keeps its field order", expr: `$keys(p)`,
			data: map[string]any{"p": goValuesPerson{ID: "1"}}, want: `["id","first_name","joined"]`,
		},
		{
			desc: "embedded field, string option and skipped field",
			expr: `$string(o)`,
			data: map[string]any{"o": goValuesOptions{Zeta: "z", goValuesInner: goValuesInner{Deep: "d"}, Count: 2, Skip: "x", Alpha: "a"}},
			want: `"{\"zeta\":\"z\",\"Deep\":\"d\",\"count\":\"2\",\"alpha\":\"a\"}"`,
		},
		{desc: "map with text keys", expr: "a.`1-2`", data: map[string]any{"a": map[goValuesKey]int{{1, 2}: 7}}, want: `7`},
		{desc: "pointer to slice", expr: `$sum(a)`, data: map[string]any{"a": &[]int{1, 2}}, want: `3`},
		{desc: "nil slice is null", expr: `$type(a)`, data: map[string]any{"a": []string(nil)}, want: `"null"`},
		{desc: "sort a []int", expr: `$sort(a)`, data: map[string]any{"a": []int{3, 1, 2}}, want: `[1,2,3]`},
		{desc: "nil pointer is null", expr: `$type(p)`, data: map[string]any{"p": (*goValuesPerson)(nil)}, want: `"null"`},
		{desc: "pointer to map", expr: `p.b`, data: map[string]any{"p": &map[string]any{"b": "x"}}, want: `"x"`},
		{desc: "root []map[string]any", expr: `$[1].id`, data: people, want: `"456"`},
		{desc: "root struct", expr: `first_name`, data: goValuesPerson{FirstName: "Ann"}, want: `"Ann"`},
		{desc: "typed values inside []any", expr: `$sum($.n)`, data: []any{map[string]int{"n": 1}, map[string]any{"n": int64(2)}}, want: `3`},
		{
			desc: "whole input", expr: `$string($)`, data: map[string]any{"b": []int{1}, "a": people[:1]},
			want: `"{\"a\":[{\"first_name\":\"John\",\"id\":\"123\"}],\"b\":[1]}"`,
		},
		{
			desc: "typed variable", expr: `"y" in $v and $sum($n) = 3`,
			vars: map[string]any{"v": []string{"x", "y"}, "n": []int{1, 2}}, want: `true`,
		},
		{
			desc: "variable of struct",
			expr: `$p.first_name`,
			vars: map[string]any{"p": goValuesPerson{FirstName: "Ann"}},
			want: `"Ann"`,
		},
	}
	for _, tC := range testCases {
		t.Run(tC.desc, func(t *testing.T) {
			expr, err := gnata.Compile(tC.expr)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(tC.data)
			if err != nil {
				t.Fatal(err)
			}
			bytesResult, err := expr.EvalBytesWithVars(context.Background(), raw, roundTripVars(t, tC.vars))
			if err != nil {
				t.Fatalf("EvalBytesWithVars: %v", err)
			}
			if got := marshalResult(t, bytesResult); got != tC.want {
				t.Fatalf("EvalBytesWithVars on the JSON: got %s, want %s", got, tC.want)
			}
			stream := gnata.NewStreamEvaluator([]*gnata.Expression{expr})
			for via, eval := range map[string]func() (any, error){
				"EvalWithVars": func() (any, error) { return expr.EvalWithVars(context.Background(), tC.data, tC.vars) },
				"EvalBytesWithVars, typed vars": func() (any, error) {
					return expr.EvalBytesWithVars(context.Background(), raw, tC.vars)
				},
				"EvalWithCustomEnvironmentAndVars": func() (any, error) {
					return expr.EvalWithCustomEnvironmentAndVars(context.Background(), tC.data, gnata.NewCustomEnvironment(nil), tC.vars)
				},
				"StreamEvaluator.EvalPreparsed": func() (any, error) {
					if len(tC.vars) > 0 {
						return expr.EvalWithVars(context.Background(), tC.data, tC.vars) // EvalPreparsed takes no vars
					}
					results, err := stream.EvalPreparsed(context.Background(), tC.data, "", []int{0})
					if err != nil {
						return nil, err
					}
					return results[0], nil
				},
				"StreamEvaluator.EvalManyWithVars": func() (any, error) {
					results, err := stream.EvalManyWithVars(context.Background(), raw, tC.vars, "", []int{0})
					if err != nil {
						return nil, err
					}
					return results[0], nil
				},
			} {
				result, err := eval()
				if err != nil {
					t.Fatalf("%s: %v", via, err)
				}
				if got := marshalResult(t, result); got != tC.want {
					t.Fatalf("%s: got %s, want %s", via, got, tC.want)
				}
			}
		})
	}
}

// goValuesAged has its fields in the order encoding/json sorts a map's
// keys, so its JSON reads the same either way.
type goValuesAged struct {
	Age  int    `json:"age"`
	Name string `json:"name"`
}

// A Go value is read where the expression reaches it: through a variable
// bound again, $eval, a function's argument, context or result, a
// predicate's context, a lambda's parameter, a sort, a wildcard or a
// transform. Each gives what it gives on the JSON the values encode to.
func TestEvalGoValuesWhereReached(t *testing.T) { //nolint:funlen // TDT data
	doc := func() map[string]any {
		return map[string]any{
			"people": []goValuesAged{{Age: 31, Name: "Ann"}, {Age: 45, Name: "Bob"}, {Age: 27, Name: "Cy"}},
			"objs":   []any{goValuesAged{Age: 1, Name: "x"}, map[string]any{"name": "y", "age": int8(2)}},
			"tags":   []string{"b", "a"},
			"grid":   [][]int{{1, 2}, {3}},
			"n":      5,
			"a":      map[string]any{"n": 5, "tags": []string{"t"}, "b": map[string]int{"n": 6}},
			"expr":   "$v.n = 5",
		}
	}
	env := gnata.NewCustomEnvironment(map[string]gnata.CustomFunc{
		"id":    func(args []any, _ any) (any, error) { return args[0], nil },
		"focus": func(_ []any, focus any) (any, error) { return focus, nil },
		"strs":  func([]any, any) (any, error) { return []string{"p", "q"}, nil },
		"made":  func([]any, any) (any, error) { return map[string]any{"n": 7, "list": []int{1, 2}}, nil },
	})
	exprs := []string{
		`($x := $v; $x := $x.a; $x.n = 5)`,
		`($x := a; $x := $x.b; $x.n)`,
		`"$v.n = 5" ~> $eval`,
		`$eval(expr)`,
		`$eval("n + 1")`,
		`$eval("people[0].name", $v)`,
		`$count($id(tags))`,
		`$id(n) + 1`,
		`$id($v).a.b.n`,
		`$id(people)[1].name`,
		`$count($strs())`,
		`$strs()[1]`,
		`$made().n + $sum($made().list)`,
		`a.$focus().n`,
		`people[$focus().age > 30].name`,
		`people[$.age > 30].name`,
		`people[$count($keys($)) = 2].name`,
		`people[age > 30][0].name`,
		`people[age > 30]`,
		`people[0]`,
		`people[-1].name`,
		`$v.people[1].name`,
		`$v.people[name = "Cy"].age`,
		`$v[n = 5].tags`,
		`$map(people, function($p) { $p.name })`,
		`$filter(people, function($p) { $p.age > 30 }).name`,
		`$single(people, function($p) { $p.age > 40 }).name`,
		`$reduce(grid, function($a, $b) { $append($a, $b) })`,
		`$each(a, function($val, $key) { $key & $type($val) })`,
		`$sift($, function($val) { $type($val) = "number" })`,
		`people.$string()`,
		`people.(name & age)`,
		`people.{"n": name, "self": $}`,
		`$count(people)`,
		`$count(people[age > 30])`,
		`$exists(grid) and $exists(a.b) and $not($exists(a.zz))`,
		`$type(tags) & $type(n) & $type(a) & $type(people[0])`,
		`$keys(people)`,
		`$keys(a.b)`,
		`$lookup($, "n") + 1`,
		`$lookup(people, "name")`,
		`$lookup(a, "b").n`,
		`*.name`,
		`a.*`,
		`**.age`,
		`people^(age).name`,
		`people^(>age)[0]`,
		`people#$i[$i = 1].name`,
		`people@$p.$p.name`,
		`people.name.%.age`,
		`$.{"t": tags, "c": $count(tags)}`,
		`$ ~> |a|{"x": 1}|`,
		`a ~> |$|{"tags": $count(tags)}|`,
		`objs.name`,
		`objs[0].name`,
		`objs[age = 2]`,
		`grid[0][1]`,
		`grid[1]`,
		`grid.$sum($)`,
		`$sort(tags)`,
		`tags ~> $join(",")`,
		`$spread(people[0])`,
		`$merge(people)`,
		`$string(people[0])`,
		`[people.name]`,
		`"a" in tags`,
		`n in grid[0]`,
		`tags[0] & tags[1]`,
		`$`,
		`$$.a.b`,
		`$v`,
		`{"k": people[0], "v": $v.tags}`,
		`people[0] = people[0] and tags = $v.tags`,
		`$distinct(grid)`,
		`$zip(tags, people)`,
		`$append(tags, people.name)`,
	}
	jsonOf := func(v any) any {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var out any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, src := range exprs {
		t.Run(src, func(t *testing.T) {
			expr, err := gnata.Compile(src)
			if err != nil {
				t.Fatal(err)
			}
			want, wantErr := expr.EvalWithCustomEnvironmentAndVars(
				context.Background(), jsonOf(doc()), env, map[string]any{"v": jsonOf(doc())})
			for via, eval := range map[string]func() (any, error){
				"Eval": func() (any, error) {
					return expr.EvalWithCustomEnvironmentAndVars(context.Background(), doc(), env, map[string]any{"v": doc()})
				},
				"EvalBytes, typed vars": func() (any, error) {
					raw, err := json.Marshal(doc())
					if err != nil {
						return nil, err
					}
					return expr.EvalBytesWithCustomEnvironmentAndVars(context.Background(), raw, env, map[string]any{"v": doc()})
				},
			} {
				got, err := eval()
				if (err == nil) != (wantErr == nil) || err != nil && code(err) != code(wantErr) {
					t.Fatalf("%s: got error %v, want %v", via, err, wantErr)
				}
				if a, b := marshalResult(t, got), marshalResult(t, want); a != b {
					t.Fatalf("%s:\n got  %s\n want %s", via, a, b)
				}
			}
		})
	}
}

// roundTripVars returns vars as their JSON decodes, so EvalBytesWithVars
// gets the values it got before Go values were converted.
func roundTripVars(t *testing.T, vars map[string]any) map[string]any {
	t.Helper()
	if vars == nil {
		return nil
	}
	raw, err := json.Marshal(vars)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func marshalResult(t *testing.T, result any) string {
	t.Helper()
	b, err := json.Marshal(gnata.NormalizeValue(result))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type goValuesStatus string

type goValuesClient struct{ Name string }

// A value of the caller's that the expression passes through unchanged
// comes back as it was given, in the result and in a custom function's
// arguments, while a value it computes is in the evaluator's shapes.
func TestEvalGoValuesComeBackAsGiven(t *testing.T) {
	tags := []string{"a", "b"}
	people := []map[string]any{{"id": "1", "first_name": "John"}}
	client := &goValuesClient{Name: "c"}
	person := goValuesPerson{FirstName: "Ann"}
	persons := []goValuesPerson{person}
	plainMap, plainArray := &map[string]any{"k": 1.0}, &[]any{"a"}
	data := map[string]any{
		"persons": persons, "pm": plainMap, "pa": plainArray, "m": *plainMap,
		"tags": tags, "people": people, "n": 5, "big": int64(1714471872), "u": uint8(7), "f": float32(0.1),
		"status": goValuesStatus("active"), "label": "active", "num": json.Number("5"), "person": person,
	}
	testCases := []struct {
		desc string
		expr string
		want any
		same bool // want is a pointer, and the result must be that pointer
	}{
		{desc: "[]string", expr: `tags`, want: tags},
		{desc: "[]map[string]any", expr: `people`, want: people},
		{desc: "int", expr: `n`, want: 5},
		{desc: "int64 variable", expr: `$big`, want: int64(1714471872)},
		{desc: "uint8", expr: `u`, want: uint8(7)},
		{desc: "float32", expr: `f`, want: float32(0.1)},
		{desc: "named string, as a string", expr: `status`, want: "active"},
		{desc: "string computed from a named string", expr: `$trim(status)`, want: "active"},
		{desc: "item of a []struct", expr: `persons[0]`, want: person},
		{desc: "struct", expr: `person`, want: person},
		{desc: "pointer variable", expr: `$c`, want: client, same: true},
		{desc: "pointer to a map[string]any", expr: `pm`, want: plainMap, same: true},
		{desc: "pointer to a []any", expr: `pa`, want: plainArray, same: true},
		{desc: "pointer to a map[string]any, as an argument", expr: `$use(pm)`, want: plainMap, same: true},
		{desc: "pointer to a map[string]any, twice", expr: `[pm, pm][1]`, want: plainMap, same: true},
		{desc: "pointer variable to a map[string]any", expr: `$pm`, want: plainMap, same: true},
		{desc: "what a pointer to a map[string]any points to", expr: `m`, want: *plainMap},
		{desc: "field through a pointer to a map[string]any", expr: `pm.k`, want: 1.0},
		{desc: "inside an object", expr: `{"t": tags, "n": n}`, want: map[string]any{"t": tags, "n": 5}},
		{desc: "copied by $clone", expr: `$clone(tags)`, want: tags},
		{desc: "a filtered item", expr: `people[id = "1"]`, want: people[0]},
		{desc: "custom function argument", expr: `$use($c)`, want: client},
		{desc: "custom function argument inside an object", expr: `$use({"t": tags}).t`, want: tags},
		{desc: "a string equal to a named string's", expr: `label`, want: "active"},
		{desc: "the caller's json.Number", expr: `num`, want: json.Number("5")},
		{desc: "computed number", expr: `n + 1`, want: float64(6)},
		{desc: "computed string", expr: `$string(n)`, want: "5"},
		{desc: "computed array", expr: `tags[[0..1]]`, want: []any{"a", "b"}},
		{desc: "field of a struct", expr: `person.first_name`, want: "Ann"},
	}
	env := gnata.NewCustomEnvironment(map[string]gnata.CustomFunc{
		"use": func(args []any, _ any) (any, error) { return args[0], nil },
	})
	for _, tC := range testCases {
		t.Run(tC.desc, func(t *testing.T) {
			expr, err := gnata.Compile(tC.expr)
			if err != nil {
				t.Fatal(err)
			}
			vars := map[string]any{"c": client, "big": int64(1714471872), "pm": plainMap}
			got, err := expr.EvalWithCustomEnvironmentAndVars(context.Background(), data, env, vars)
			if err != nil {
				t.Fatal(err)
			}
			got = gnata.NormalizeValue(got)
			if !reflect.DeepEqual(got, tC.want) {
				t.Fatalf("got %#v, want %#v", got, tC.want)
			}
			if tC.same && reflect.ValueOf(got).Pointer() != reflect.ValueOf(tC.want).Pointer() {
				t.Fatalf("got %p, want the caller's pointer %p", got, tC.want)
			}
		})
	}
}

// A filter or an index over a []map[string]any reads the field it names of
// each item, and converts nothing else in them.
func TestEvalGoValuesReadsItemsByField(t *testing.T) {
	calls := 0
	people := []map[string]any{
		{"id": 1, "name": "Ann", "big": countingMarshaler{&calls}},
		nil,
		{"id": 2, "name": "Bob", "big": countingMarshaler{&calls}},
	}
	vars := map[string]any{"people": people}
	testCases := []struct {
		expr string
		want string
	}{
		{expr: `people[id = 2].name`, want: `"Bob"`},
		{expr: `$people[id = 2].name`, want: `"Bob"`},
		{expr: `people[0].name & people[-1].name`, want: `"AnnBob"`},
		{expr: `people.name`, want: `["Ann","Bob"]`},
		{expr: `$count(people)`, want: `3`},
		{expr: `people[1] = null`, want: `true`},
		{expr: `$map([1, 2], function($i) { $people[id = $i].name })`, want: `["Ann","Bob"]`},
	}
	for _, tC := range testCases {
		t.Run(tC.expr, func(t *testing.T) {
			expr, err := gnata.Compile(tC.expr)
			if err != nil {
				t.Fatal(err)
			}
			got, err := expr.EvalWithVars(context.Background(), map[string]any{"people": people}, vars)
			if err != nil {
				t.Fatal(err)
			}
			if s := marshalResult(t, got); s != tC.want || calls != 0 {
				t.Fatalf("got %s after %d encodings, want %s after none", s, calls, tC.want)
			}
		})
	}
	expr, err := gnata.Compile(`people[id = 2]`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := expr.Eval(context.Background(), map[string]any{"people": people})
	if err != nil {
		t.Fatal(err)
	}
	if item, ok := got.(map[string]any); !ok || reflect.ValueOf(item).Pointer() != reflect.ValueOf(people[2]).Pointer() {
		t.Fatalf("got %#v, want the caller's map", got)
	}
}

// A custom function may change the values it is given and return the same
// one again, so nothing read before a call is reused after it, with or
// without Go values in the input.
func TestEvalGoValuesCustomFuncChanges(t *testing.T) {
	newEnv := func() *gnata.CustomEnvironment {
		counter := map[string]any{"n": 0}
		return gnata.NewCustomEnvironment(map[string]gnata.CustomFunc{
			"bump": func([]any, any) (any, error) {
				counter["n"] = counter["n"].(int) + 1
				return counter, nil
			},
			"add": func(args []any, _ any) (any, error) {
				state := args[0].(map[string]any)
				state["ids"] = append(state["ids"].([]string), args[1].(string))
				return nil, nil
			},
		})
	}
	ctx := context.Background()
	eval := func(t *testing.T, src string, run func(*gnata.Expression) (any, error)) string {
		t.Helper()
		expr, err := gnata.Compile(src)
		if err != nil {
			t.Fatal(err)
		}
		got, err := run(expr)
		if err != nil {
			t.Fatal(err)
		}
		return marshalResult(t, got)
	}
	const bumps, bumped = `[$bump().n, $bump().n, $bump().n]`, `[1,2,3]`
	t.Run("the same map returned again", func(t *testing.T) {
		if got := eval(t, bumps, func(e *gnata.Expression) (any, error) {
			return e.EvalWithCustomEnvironmentAndVars(ctx, nil, newEnv(), nil)
		}); got != bumped {
			t.Fatalf("got %s, want %s", got, bumped)
		}
	})
	t.Run("the same map returned again, on JSON", func(t *testing.T) {
		if got := eval(t, bumps, func(e *gnata.Expression) (any, error) {
			return e.EvalBytesWithCustomEnvironmentAndVars(ctx, json.RawMessage(`{}`), newEnv(), nil)
		}); got != bumped {
			t.Fatalf("got %s, want %s", got, bumped)
		}
	})
	t.Run("a result on JSON is not encoded", func(t *testing.T) {
		calls := 0
		handle := countingMarshaler{calls: &calls}
		env := gnata.NewCustomEnvironment(map[string]gnata.CustomFunc{
			"make": func([]any, any) (any, error) { return handle, nil },
			"use":  func(args []any, _ any) (any, error) { _, ok := args[0].(countingMarshaler); return ok, nil },
		})
		if got := eval(t, `[$use($make()), $use($make())]`, func(e *gnata.Expression) (any, error) {
			return e.EvalBytesWithCustomEnvironmentAndVars(ctx, json.RawMessage(`{}`), env, nil)
		}); got != `[true,true]` || calls != 0 {
			t.Fatalf("got %s after %d encodings, want [true,true] after none", got, calls)
		}
	})
	t.Run("a variable changed", func(t *testing.T) {
		const src = `($before := $string($state); $add($state, "y"); [$before, $string($state), $state])`
		const want = `["{\"ids\":[\"x\"]}","{\"ids\":[\"x\",\"y\"]}",{"ids":["x","y"]}]`
		vars := map[string]any{"state": map[string]any{"ids": []string{"x"}}}
		if got := eval(t, src, func(e *gnata.Expression) (any, error) {
			return e.EvalWithCustomEnvironmentAndVars(ctx, nil, newEnv(), vars)
		}); got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	})
}

// A lambda one evaluation returns reads the variables it captured, when
// another evaluation calls it, as the first one did.
// A custom function takes a field's value as the caller gave it, as it
// takes a variable's, also when reading the value gives a scalar, which
// cannot be traced back to the value it was read from.
func TestEvalGoValuesCustomFuncTakesFieldsAsGiven(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	dur := &goValuesDur{D: 1}
	var none *goValuesDur
	doc := map[string]any{
		"at": now, "status": goValuesStatus("open"), "n": 5, "dur": dur, "none": none, "s": "plain",
		"tags": []string{"a"}, "client": &goValuesClient{Name: "c"},
	}
	data := map[string]any{"at": now, "doc": doc, "docs": []any{doc, doc}}
	env := gnata.NewCustomEnvironment(map[string]gnata.CustomFunc{
		"type": func(args []any, _ any) (any, error) { return fmt.Sprintf("%T", args[0]), nil },
	})
	testCases := []struct{ expr, want string }{
		{`$type(at)`, "time.Time"},
		{`$type(doc.at)`, "time.Time"},
		{`$type($.doc.at)`, "time.Time"},
		{`$type($d.at)`, "time.Time"},
		{`$type(docs[1].at)`, "time.Time"},
		{`$type(doc.status)`, "gnata_test.goValuesStatus"},
		{`$type(doc.n)`, "int"},
		{`$type(doc.dur)`, "*gnata_test.goValuesDur"},
		{`$type(doc.client)`, "*gnata_test.goValuesClient"},
		{`$type(doc.tags)`, "[]string"},
		{`$type(doc.s)`, "string"},
		{`$type(doc.none)`, "<nil>"},
		// Read by the expression, it is the string its JSON holds.
		{`$type(doc.at & "")`, "string"},
		{`$type(docs.at)`, "[]interface {}"},
		{`$string(doc.at)`, "2026-01-02T03:04:05Z"},
	}
	for _, tC := range testCases {
		t.Run(tC.expr, func(t *testing.T) {
			expr, err := gnata.Compile(tC.expr)
			if err != nil {
				t.Fatal(err)
			}
			got, err := expr.EvalWithCustomEnvironmentAndVars(context.Background(), data, env, map[string]any{"d": doc})
			if err != nil {
				t.Fatal(err)
			}
			if got != tC.want {
				t.Fatalf("got %v, want %s", got, tC.want)
			}
		})
	}
}

// A custom function passed only numbers, strings and bools can change none
// of the caller's values, so what was read before it ran is not read again;
// one passed an object can, so it is.
func TestEvalGoValuesReadAgainAfterCustomFunc(t *testing.T) {
	env := gnata.NewCustomEnvironment(map[string]gnata.CustomFunc{
		"use": func([]any, any) (any, error) { return nil, nil },
	})
	ids := make([]any, 200)
	for i := range ids {
		ids[i] = map[string]any{"id": float64(i)}
	}
	testCases := []struct {
		desc, expr string
		wantReads  int
	}{
		{desc: "scalar arguments", expr: `ids.id.($use($); $count($$.big.rows))`, wantReads: 1},
		{desc: "an object argument", expr: `ids.($use(id); $count($$.big.rows))`, wantReads: len(ids)},
	}
	for _, tC := range testCases {
		t.Run(tC.desc, func(t *testing.T) {
			expr, err := gnata.Compile(tC.expr)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			data := map[string]any{"ids": ids, "big": rowsMarshaler{&calls}}
			got, err := expr.EvalWithCustomEnvironmentAndVars(context.Background(), data, env, nil)
			if err != nil {
				t.Fatal(err)
			}
			if counts, ok := got.([]any); !ok || len(counts) != len(ids) || counts[0] != float64(3) {
				t.Fatalf("got %v", got)
			}
			if calls != tC.wantReads {
				t.Fatalf("big read %d times, want %d", calls, tC.wantReads)
			}
		})
	}
}

// A custom function's result is read where the expression reads it, and
// not at all where the expression only hands it on.
func TestEvalGoValuesCustomFuncResultReadWhereUsed(t *testing.T) {
	testCases := []struct {
		expr      string
		wantReads int
	}{
		{expr: `$make()`},
		{expr: `{"made": $make()}`},
		{expr: `$count($make())`},
		{expr: `$use($make())`},
		{expr: `$make().big.rows[0]`, wantReads: 1},
		{expr: `$string($make())`, wantReads: 1},
		{expr: `$make() = 1`, wantReads: 1},
		{expr: `[$make()]`, wantReads: 1},
	}
	for _, tC := range testCases {
		t.Run(tC.expr, func(t *testing.T) {
			expr, err := gnata.Compile(tC.expr)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			made := map[string]any{"big": rowsMarshaler{&calls}}
			env := gnata.NewCustomEnvironment(map[string]gnata.CustomFunc{
				"make": func([]any, any) (any, error) { return made, nil },
				"use":  func(args []any, _ any) (any, error) { return len(args), nil },
			})
			if _, err := expr.EvalWithCustomEnvironmentAndVars(context.Background(), map[string]any{}, env, nil); err != nil {
				t.Fatal(err)
			}
			if calls != tC.wantReads {
				t.Fatalf("result read %d times, want %d", calls, tC.wantReads)
			}
		})
	}
}

// rowsMarshaler is a value whose JSON is an object of three rows, counting
// the times encoding/json encodes it.
type rowsMarshaler struct{ calls *int }

func (m rowsMarshaler) MarshalJSON() ([]byte, error) {
	*m.calls++
	return []byte(`{"rows":[1,2,3]}`), nil
}

// A value of JSON shapes that an expression selects whole is handed back
// without a walk over it.
func TestEvalGoValuesResultNotWalked(t *testing.T) {
	wide := make(map[string]any, 1000)
	for i := range 1000 {
		wide[strconv.Itoa(i)] = map[string]any{"x": float64(i), "y": []any{"a"}}
	}
	data := map[string]any{"wide": wide, "n": 1.0}
	for _, src := range []string{`wide`, `{"w": wide, "n": n}`, `n > 0 ? wide : n`} {
		t.Run(src, func(t *testing.T) {
			expr, err := gnata.Compile(src)
			if err != nil {
				t.Fatal(err)
			}
			allocs := testing.AllocsPerRun(20, func() {
				if _, err := expr.Eval(context.Background(), data); err != nil {
					t.Fatal(err)
				}
			})
			if allocs > 20 {
				t.Fatalf("%v allocations for a value passed through", allocs)
			}
		})
	}
}

func TestEvalGoValuesLambdaInLaterEvaluation(t *testing.T) {
	ctx := context.Background()
	compile := func(src string) *gnata.Expression {
		expr, err := gnata.Compile(src)
		if err != nil {
			t.Fatal(err)
		}
		return expr
	}
	vars := map[string]any{"strs": []string{"p", "q", "r"}, "t": map[string]int{"a": 1}, "n": 5}
	fn, err := compile(`function(){ [$count($strs), $strs[0], $keys($t), $n + 1, $join($strs)] }`).EvalWithVars(ctx, nil, vars)
	if err != nil {
		t.Fatal(err)
	}
	strs, err := compile(`function(){ $strs }`).EvalWithVars(ctx, nil, vars)
	if err != nil {
		t.Fatal(err)
	}
	env := gnata.NewCustomEnvironment(map[string]gnata.CustomFunc{
		"fn": func([]any, any) (any, error) { return fn, nil },
	})
	const read = `[3,"p","a",6,"pqr"]`
	got, err := compile(`$fn()()`).EvalBytesWithCustomEnvironmentAndVars(ctx, json.RawMessage(`{}`), env, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s := marshalResult(t, got); s != read {
		t.Fatalf("on JSON, through a custom function: got %s, want %s", s, read)
	}
	// The lambda reads its variables wherever the function's result holds
	// it, and whatever calls it.
	nested := gnata.NewCustomEnvironment(map[string]gnata.CustomFunc{
		"fns": func([]any, any) (any, error) { return map[string]any{"list": []any{fn}}, nil },
	})
	for _, src := range []string{`$fns().list[0]()`, `($f := $fns().list[0]; $f())`, `$map($fns().list, function($f) { $f() })[0]`} {
		got, err := compile(src).EvalBytesWithCustomEnvironmentAndVars(ctx, json.RawMessage(`{}`), nested, nil)
		if err != nil {
			t.Fatal(err)
		}
		if s := marshalResult(t, got); s != read {
			t.Fatalf("on JSON, %s: got %s, want %s", src, s, read)
		}
	}
	call := compile(`{"read": $f(), "whole": $g()}`)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			got, err := call.EvalWithVars(ctx, nil, map[string]any{"f": fn, "g": strs})
			if err != nil {
				t.Error(err)
				return
			}
			const want = `{"read":[3,"p","a",6,"pqr"],"whole":["p","q","r"]}`
			if s, err := json.Marshal(gnata.NormalizeValue(got)); err != nil || string(s) != want {
				t.Errorf("got %s (%v), want %s", s, err, want)
			}
			if whole, ok := gnata.NormalizeValue(got).(map[string]any)["whole"].([]string); !ok || &whole[0] != &vars["strs"].([]string)[0] {
				t.Errorf("got %#v, want the caller's []string", got)
			}
		})
	}
	wg.Wait()
}

// Converting never modifies the caller's data, and the result holds copies
// where values were converted.
func TestEvalGoValuesLeavesInputAlone(t *testing.T) {
	newData := func() map[string]any {
		return map[string]any{
			"a": []any{map[string]any{"n": 1, "s": []string{"x"}}, "keep"},
			"b": map[string]any{"c": map[string]int{"d": 2}},
		}
	}
	data := newData()
	for _, src := range []string{
		`a`, `$`, `b.c.d`, `a[0].n + b.c.d`, `$sort(b.c.*)`, `$reverse(a[0].s)`,
		`$append(a[0].s, "y")`, `$ ~> |a|{"seen": true}|`, `$ ~> |b.c|{"d": 3}|`,
	} {
		expr, err := gnata.Compile(src)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := expr.Eval(context.Background(), data); err != nil {
			t.Fatalf("%s: %v", src, err)
		}
		if !reflect.DeepEqual(data, newData()) {
			t.Fatalf("%s changed the input to %#v", src, data)
		}
	}
}

// countingMarshaler counts the times encoding/json encodes it.
type countingMarshaler struct{ calls *int }

func (m countingMarshaler) MarshalJSON() ([]byte, error) {
	*m.calls++
	return []byte(`{"big":true}`), nil
}

// A value is converted where the expression reads it, so one under a
// field it doesn't read never is.
func TestEvalGoValuesConvertsOnlyWhatIsRead(t *testing.T) {
	testCases := []struct {
		expr    string
		convert bool
	}{
		{expr: `order.status`},
		{expr: `order[status = "x"].id`},
		{expr: `$count(order)`},
		{expr: `history.big`, convert: true},
		{expr: `$keys($)`},
		{expr: `$exists(order)`},
		{expr: `$lookup($, "order").status`},
		{expr: `$type($)`},
		{expr: `$count([order][0])`},
		{expr: `$lookup($, "history")`, convert: true},
		{expr: `$spread($)`, convert: true},
		{expr: `$string($)`, convert: true},
		{expr: `*.big`, convert: true},
		{expr: `order.status & $v`},
		{expr: `$.order.status`},
		{expr: `$$.order.status`},
		{expr: `(order).status`},
		{expr: `$map([1], function($x) { order.status })`},
		// The result is handed back as it came, so nothing reads into it.
		{expr: `$`},
		{expr: `{"all": $, "order": order}`},
		{expr: `$map($, function($v) { $v.order.status })`},
		{expr: `$filter($, function($v) { $v.order.status = "y" })`},
		{expr: `$map([$], function($v) { $string($v) })`, convert: true},
		{expr: `$map([$], function($v, $i, $all) { $v.status })`, convert: true},
		{expr: `[$]`, convert: true},
		{expr: `$ ~> $string()`, convert: true},
		{expr: `**.status`, convert: true},
	}
	for _, tC := range testCases {
		t.Run(tC.expr, func(t *testing.T) {
			expr, err := gnata.Compile(tC.expr)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			data := map[string]any{"history": countingMarshaler{&calls}, "order": map[string]any{"status": "x", "id": 1}}
			if _, err := expr.EvalWithVars(context.Background(), data, map[string]any{"v": "y"}); err != nil {
				t.Fatal(err)
			}
			if got := calls > 0; got != tC.convert {
				t.Fatalf("history converted: %v, want %v", got, tC.convert)
			}
			calls = 0
			ordered := gnata.NewOrderedMap()
			ordered.Set("history", data["history"])
			ordered.Set("order", data["order"])
			if _, err := expr.EvalWithVars(context.Background(), ordered, map[string]any{"v": "y"}); err != nil {
				t.Fatal(err)
			}
			if got := calls > 0; got != tC.convert {
				t.Fatalf("history in an OrderedMap converted: %v, want %v", got, tC.convert)
			}
		})
	}
}

// A variable the expression doesn't read is never converted, and one it
// reads fields of is converted where it reads them.
func TestEvalGoValuesConvertsOnlyVarsRead(t *testing.T) {
	testCases := []struct {
		expr    string
		convert bool
	}{
		{expr: `id & $b.x`},
		{expr: `$r.status = 200`},
		{expr: `$r.items[status = 200].id`},
		{expr: `($r := {"status": 1}; $r.status)`},
		{expr: `($f := function() { $r.status }; $f())`},
		{expr: `$r`},
		{expr: `{"r": $r}`},
		{expr: `[$r]`, convert: true},
		{expr: `$string($r.body)`, convert: true},
		{expr: `$r.*`, convert: true},
		{expr: `$eval("$r")`, convert: true},
		{expr: `($ ? ($r := 1) : 0; $r.status)`},
		{expr: `($x := $r; $x := $x.status; $x = 200)`},
		{expr: `($x := $r; $string($x))`, convert: true},
		{expr: `($x := $r; [$x])`, convert: true},
		{expr: `($r)`},
		{expr: `$r ? 1 : 2`},
		{expr: `$r and $r.status = 200`},
		{expr: `$r ? $r : 0`},
		{expr: `[$r ? $r : 0]`, convert: true},
	}
	for _, tC := range testCases {
		t.Run(tC.expr, func(t *testing.T) {
			expr, err := gnata.Compile(tC.expr)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			vars := map[string]any{
				"b": map[string]any{"x": "y", "big": countingMarshaler{&calls}},
				"r": map[string]any{"status": 200, "body": countingMarshaler{&calls}},
			}
			for via, eval := range map[string]func() (any, error){
				"EvalWithVars": func() (any, error) {
					return expr.EvalWithVars(context.Background(), map[string]any{"id": "1"}, vars)
				},
				"EvalBytesWithVars": func() (any, error) {
					return expr.EvalBytesWithVars(context.Background(), json.RawMessage(`{"id":"1"}`), vars)
				},
				"StreamEvaluator.EvalManyWithVars": func() (any, error) {
					stream := gnata.NewStreamEvaluator([]*gnata.Expression{expr})
					return stream.EvalManyWithVars(context.Background(), json.RawMessage(`{"id":"1"}`), vars, "", []int{0})
				},
			} {
				calls = 0
				if _, err := eval(); err != nil {
					t.Fatalf("%s: %v", via, err)
				}
				if got := calls > 0; got != tC.convert {
					t.Fatalf("%s: unread value converted: %v, want %v", via, got, tC.convert)
				}
			}
		})
	}
}

// A stream batch hands back the caller's value even when one expression
// reads a value another expression's conversion already copied.
func TestEvalGoValuesStreamComesBackAsGiven(t *testing.T) {
	a := map[string]any{"x": 1, "y": 2}
	exprs := make([]*gnata.Expression, 0, 2)
	for _, src := range []string{`a.x`, `a`} {
		expr, err := gnata.Compile(src)
		if err != nil {
			t.Fatal(err)
		}
		exprs = append(exprs, expr)
	}
	results, err := gnata.NewStreamEvaluator(exprs).EvalPreparsed(context.Background(), map[string]any{"a": a}, "", []int{0, 1})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := results[1].(map[string]any)
	if !ok || reflect.ValueOf(got).UnsafePointer() != reflect.ValueOf(a).UnsafePointer() {
		t.Fatalf("got %#v, want the caller's map", results[1])
	}
}

// Values with no JSON form, and the evaluator's own values, pass through:
// a custom function gets back the function or channel a variable holds.
func TestEvalGoValuesPassThrough(t *testing.T) {
	ch := make(chan int)
	fn := func() string { return "f" }
	env := gnata.NewCustomEnvironment(map[string]gnata.CustomFunc{
		"kind": func(args []any, _ any) (any, error) {
			switch args[0].(type) {
			case chan int:
				return "chan", nil
			case func() string:
				return "func", nil
			case map[string]any:
				return "object", nil
			}
			return "other", nil
		},
	})
	decoded, err := gnata.DecodeJSON([]byte(`{"x":1}`))
	if err != nil {
		t.Fatal(err)
	}
	expr, err := gnata.Compile(`[$kind($c), $kind($f), $kind($o), $o.x]`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := expr.EvalWithCustomEnvironmentAndVars(context.Background(), nil, env,
		map[string]any{"c": ch, "f": fn, "o": decoded})
	if err != nil {
		t.Fatal(err)
	}
	if s := marshalResult(t, got); s != `["chan","func","object",1]` {
		t.Fatalf("got %s", s)
	}
}

// Go input holding itself through a value to convert still converts, and
// in linear time: an array holding a 60-deep chain of arrays that each
// hold the next twice.
func TestEvalGoValuesSelfContainingAndShared(t *testing.T) {
	self := map[string]any{"n": 1}
	self["self"] = self
	shared := any([]int{1})
	for range 60 {
		shared = []any{shared, shared}
	}
	loop := make(goValuesLoop, 1)
	loop[0] = loop
	loopMap := goValuesLoopMap{}
	loopMap["s"] = loopMap
	sharedLoop := goValuesLoop{}
	for range 60 {
		sharedLoop = goValuesLoop{sharedLoop, sharedLoop}
	}
	var pointsAtItself any
	pointsAtItself = &pointsAtItself
	testCases := []struct {
		desc string
		expr string
		data any
		want string
	}{
		{desc: "holding itself, every field read", expr: `$count($keys($)) + self.self.self.n`, data: self, want: `3`},
		{desc: "holding itself, named fields", expr: `self.self.n`, data: self, want: `1`},
		{desc: "shared subtrees", expr: `$type($)`, data: shared, want: `"array"`},
		{desc: "shared subtrees, every field read", expr: `$count($keys($))`, data: shared, want: `0`},
		{desc: "typed slice holding itself", expr: `$count(a)`, data: map[string]any{"a": loop}, want: `1`},
		{desc: "typed map holding itself", expr: `$keys(a.s.s)`, data: map[string]any{"a": loopMap}, want: `"s"`},
		{desc: "typed shared subtrees", expr: `$count(a)`, data: map[string]any{"a": sharedLoop}, want: `2`},
		{desc: "pointer to itself", expr: `$count($keys($))`, data: map[string]any{"a": pointsAtItself, "b": 1}, want: `2`},
	}
	for _, tC := range testCases {
		t.Run(tC.desc, func(t *testing.T) {
			expr, err := gnata.Compile(tC.expr)
			if err != nil {
				t.Fatal(err)
			}
			got, err := evalWithin(t, 10*time.Second, func() (any, error) {
				return expr.Eval(context.Background(), tC.data)
			})
			if err != nil {
				t.Fatal(err)
			}
			if s := marshalResult(t, got); s != tC.want {
				t.Fatalf("got %s, want %s", s, tC.want)
			}
		})
	}
}

type (
	goValuesLoop    []goValuesLoop
	goValuesLoopMap map[string]goValuesLoopMap
)

// A result holding input that contains itself is still restored, and in
// linear time.
func TestEvalGoValuesRestoreSelfContaining(t *testing.T) {
	self := map[string]any{"k": "v"}
	self["self"] = self
	expr, err := gnata.Compile(`{"self": self, "n": n}`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := evalWithin(t, 10*time.Second, func() (any, error) {
		return expr.Eval(context.Background(), map[string]any{"self": self, "n": 1})
	})
	if err != nil {
		t.Fatal(err)
	}
	m, _ := gnata.NormalizeValue(got).(map[string]any)
	if m["n"] != 1 || reflect.ValueOf(m["self"]).UnsafePointer() != reflect.ValueOf(self).UnsafePointer() {
		t.Fatalf("got %#v", got)
	}
}

// Many goroutines evaluate the same Go values at once; run with -race.
func TestEvalGoValuesConcurrent(t *testing.T) {
	data := map[string]any{"people": []map[string]any{{"id": "1", "age": 30}, {"id": "2", "age": 40}}}
	expr, err := gnata.Compile(`$sum(people.age)`)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for range 32 {
		wg.Go(func() {
			got, err := expr.Eval(context.Background(), data)
			if err == nil && !gnata.DeepEqual(got, float64(70)) {
				err = errors.New("wrong sum")
			}
			if err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// goValuesDoc is an order beside a long history no expression below reads,
// as map[string]any and []any throughout.
func goValuesDoc() map[string]any {
	history := make([]any, 200)
	for i := range history {
		history[i] = map[string]any{"id": float64(i), "lines": []any{
			map[string]any{"kind": "text", "text": strings.Repeat("lorem ipsum ", 20) + fmt.Sprint(i)},
		}}
	}
	return map[string]any{
		"history":  history,
		"order":    map[string]any{"note": "leave at the door", "status": "shipped"},
		"customer": map[string]any{"region": "EU", "is_new": false},
	}
}

// typedPeople is the input of the issue: people as a []map[string]any.
func typedPeople(n int) map[string]any {
	people := make([]map[string]any, n)
	for i := range people {
		people[i] = map[string]any{"id": fmt.Sprint(i), "first_name": fmt.Sprint("name", i), "age": i}
	}
	return map[string]any{"people": people}
}

// unreadPageVars returns variables holding a response with a page of n
// items and an int status, and a small binding.
func unreadPageVars(n int) map[string]any {
	page := make([]any, n)
	for i := range page {
		page[i] = map[string]any{"id": strconv.Itoa(i), "tags": []any{"a", "b"}, "meta": map[string]any{"x": 1.0}}
	}
	return map[string]any{
		"b": map[string]any{"x": "y"},
		"r": map[string]any{"body": page, "status": 200},
	}
}

func BenchmarkEvalGoValues(b *testing.B) {
	const orderExpr = `$contains($lowercase($string(order.note)), "door") and customer.region in ["EU","UK"]`
	const personExpr = `$.people[id = $meta.person_id].first_name`
	vars := map[string]any{"meta": map[string]any{"person_id": "7"}}
	cases := []struct {
		name string
		expr string
		data any
		vars map[string]any
	}{
		{name: "json-shaped/order", expr: orderExpr, data: goValuesDoc()},
		{name: "json-shaped/whole", expr: `$count(history)`, data: goValuesDoc()},
		{name: "typed/people-10", expr: personExpr, data: typedPeople(10), vars: vars},
		{name: "typed/people-200", expr: personExpr, data: typedPeople(200), vars: vars},
		// Without vars the expression names every path it reads, so only
		// id and first_name are converted.
		{name: "typed/people-200-novars", expr: `people[id = "7"].first_name`, data: typedPeople(200)},
		// A page of 200 items in a variable the expression doesn't read,
		// beside an int that needs converting: the page is never walked.
		{name: "vars/unread-page-200", expr: `id & $b.x`, data: map[string]any{"id": "1"}, vars: unreadPageVars(200)},
	}
	for _, tC := range cases {
		expr, err := gnata.Compile(tC.expr)
		if err != nil {
			b.Fatal(err)
		}
		b.Run(tC.name+"/Eval", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := expr.EvalWithVars(context.Background(), tC.data, tC.vars); err != nil {
					b.Fatal(err)
				}
			}
		})
		// The workaround before Eval read Go values: encode, then EvalBytes.
		b.Run(tC.name+"/MarshalEvalBytes", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				raw, err := json.Marshal(tC.data)
				if err != nil {
					b.Fatal(err)
				}
				if _, err := expr.EvalBytesWithVars(context.Background(), raw, tC.vars); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestEvalGoValuesTestedAsJSON checks that a value a condition or a boolean
// operator tests, which is read only as far as its boolean takes, gives
// the boolean of the same value decoded from JSON.
func TestEvalGoValuesTestedAsJSON(t *testing.T) {
	type row struct {
		Name string `json:"name"`
		N    int    `json:"n"`
	}
	values := map[string]any{
		"emptyMap":      map[string]any{},
		"map":           map[string]any{"a": nil},
		"emptyArr":      []any{},
		"falsyArr":      []any{0.0, "", nil, false, map[string]any{}},
		"lateTruthy":    []any{0.0, "", map[string]any{"a": 1.0}},
		"nested":        []any{[]any{}, []any{0.0, []any{"x"}}},
		"nestedFalsy":   []any{[]any{}, []any{0.0, []any{""}}},
		"typedInts":     []int{0, 0, 3},
		"typedZero":     []int{0, 0},
		"typedStrings":  []string{"", ""},
		"typedMaps":     []map[string]any{{}, {"a": 1}},
		"typedEmpty":    []map[string]any{{}, nil},
		"structs":       []row{{}},
		"structPtrs":    []*row{nil, {Name: "x"}},
		"nilPtrs":       []*row{nil, nil},
		"anyOfTyped":    []any{0, "", []string{""}, row{}},
		"anyOfTypedNil": []any{0, "", (*row)(nil), map[string]int{}},
		"struct":        row{},
		"typedMap":      map[string]int{},
		"typedMapSet":   map[string]int{"a": 0},
		"nilPtr":        (*row)(nil),
		"zero":          0,
		"str":           "x",
	}
	raw, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	exprs := []string{`%s ? "t" : "f"`, `%s and true`, `%s or false`, `false or %s`, `(%s) ? "t" : "f"`, `($v := %s; $v ? "t" : "f")`}
	for name := range values {
		for _, form := range exprs {
			for _, ref := range []string{name, "$." + name, "$d." + name} {
				expr := fmt.Sprintf(form, ref)
				t.Run(expr, func(t *testing.T) {
					e, err := gnata.Compile(expr)
					if err != nil {
						t.Fatal(err)
					}
					var decoded any
					if err := json.Unmarshal(raw, &decoded); err != nil {
						t.Fatal(err)
					}
					want, err := e.EvalBytesWithVars(context.Background(), raw, map[string]any{"d": decoded})
					if err != nil {
						t.Fatal(err)
					}
					wantDecoded, err := e.EvalWithVars(context.Background(), decoded, map[string]any{"d": decoded})
					if err != nil {
						t.Fatal(err)
					}
					got, err := e.EvalWithVars(context.Background(), values, map[string]any{"d": values})
					if err != nil {
						t.Fatal(err)
					}
					if !reflect.DeepEqual(got, wantDecoded) || !reflect.DeepEqual(got, want) {
						t.Fatalf("Go values gave %v, decoded JSON %v, EvalBytes %v", got, wantDecoded, want)
					}
				})
			}
		}
	}
}

// boundExprs bind a value of the input and read the variable every way.
var boundExprs = []string{
	`($o := order; $o.id)`,
	`($o := order; $o)`,
	`($o := order; [$o])`,
	`($o := order; {"o": $o, "n": $o.next.id})`,
	`($o := order; $l := $o.lines; $l[qty > 0].sku)`,
	`($o := order; $l := $o.lines; $count($l))`,
	`($l := order.lines; $l.tags)`,
	`($l := order.lines; $sum($l.qty))`,
	`($l := order.lines; $map($l, function($v) { $v.sku }))`,
	`($l := order.lines; $f := function($i) { $l[$i].sku }; [$f(0), $f(1)])`,
	`($l := order.lines; $filter($l, function($v) { $v.qty > 1 }))`,
	`($o := order; $o.lines^(>qty).sku)`,
	`($o := order; $o ~> | lines | {"seen": true} |)`,
	`($o := order; $string($o.meta))`,
	`($o := order; $count($keys($o)))`,
	`($o := order; $o = order)`,
	`($o := order; $o.at)`,
	`($o := order; $exists($o.next.next))`,
	`($o := order; $o.next ? $o.next.lines[0].sku : "none")`,
	`($o := order; $o and $o.next)`,
	`($r := rows; $r[n = 2])`,
	`($r := rows; $r.tags)`,
	`($r := rows; $count($r))`,
	`($r := rows; $r ~> $map(function($v) { $v.n * 2 }))`,
	`($r := rows; $r@$x.{"n": $x.n})`,
	`($r := rows; $r#$i.{"i": $i, "n": n})`,
	`($p := plain; $p.list[1].deep)`,
	`($p := plain; $p.list)`,
	`($p := plain; $merge([$p, {"extra": 1}]))`,
	`($i := ids; $sort($i))`,
	`($i := ids; $i[0] + $i[1])`,
	`($i := ids; $i ~> $reduce(function($a, $b) { $a + $b }))`,
	`($a := order; $b := $a; $c := $b.lines; $c[0])`,
	`($a := order; $a := $a.next; $a := $a.lines; $a.sku)`,
	`($f := function($x) { ($y := $x.lines; $y[0].tags) }; $f(order))`,
	`($o := order; $g := function() { $o }; $g().meta.k)`,
	`($o := order; $g := function() { $o }; $g())`,
	`($x := (order.lines); $x[1])`,
	`($x := order.lines[0]; $x.tags[0])`,
	`($x := order.lines[0]; $x)`,
	`($x := $; $x.order.id)`,
	`($x := $; $count($keys($x)))`,
	`($x := $.rows; $x)`,
	`($x := order.lines.tags; $x)`,
	`($x := ids; $x; $x)`,
	`($x := order.next; $x := undefined_field; $x)`,
	`[($o := order; $o.id), ($o := rows; $o[0].n)]`,
	`($o := order; $each($o.meta, function($v, $k) { $k & $v }))`,
	`($o := order; $spread($o.meta))`,
	`($o := order; $type($o) & $type($o.lines) & $type($o.at))`,
	`($o := order; $o.*.k)`,
	`($o := order; $o.**.sku)`,
}

// TestEvalGoValuesBoundAsJSON checks that a variable an expression binds,
// which holds the value unread until the expression reads it, gives what
// the same data decoded from JSON gives, wherever the variable is read.
func TestEvalGoValuesBoundAsJSON(t *testing.T) {
	type line struct {
		SKU  string   `json:"sku"`
		Qty  int      `json:"qty"`
		Tags []string `json:"tags"`
	}
	type order struct {
		ID    int               `json:"id"`
		Lines []line            `json:"lines"`
		Meta  map[string]string `json:"meta"`
		At    time.Time         `json:"at"`
		Next  *order            `json:"next"`
	}
	inner := &order{ID: 2, Lines: []line{{SKU: "c", Qty: 5}}, Meta: map[string]string{"k": "w"}}
	data := map[string]any{
		"order": order{
			ID:    1,
			Lines: []line{{SKU: "a", Qty: 2, Tags: []string{"x", "y"}}, {SKU: "b", Qty: 0}},
			Meta:  map[string]string{"k": "v"},
			At:    time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC),
			Next:  inner,
		},
		"rows":  []map[string]any{{"n": 1, "tags": []string{"p"}}, {"n": 2}},
		"plain": map[string]any{"list": []any{1.0, map[string]any{"deep": []int{1, 2}}}, "s": "str"},
		"ids":   []int{3, 1, 2},
	}
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, expr := range boundExprs {
		t.Run(expr, func(t *testing.T) {
			e, err := gnata.Compile(expr)
			if err != nil {
				t.Fatal(err)
			}
			var decoded any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			want, wantErr := e.Eval(context.Background(), decoded)
			got, gotErr := e.Eval(context.Background(), data)
			if (wantErr == nil) != (gotErr == nil) {
				t.Fatalf("Go values gave error %v, decoded JSON %v", gotErr, wantErr)
			}
			wantJSON, err := json.Marshal(want)
			if err != nil {
				t.Fatal(err)
			}
			gotJSON, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			// A struct's fields keep their order, so compare the values.
			var gotValue, wantValue any
			if err := json.Unmarshal(gotJSON, &gotValue); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(wantJSON, &wantValue); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotValue, wantValue) {
				t.Fatalf("Go values gave %s, decoded JSON %s", gotJSON, wantJSON)
			}
		})
	}
}

// TestEvalPlainPathAsJSON checks a path of plain field names, which runs as
// one lookup per step over nested objects, against EvalBytes on the same
// JSON for every kind of value a step can find.
func TestEvalPlainPathAsJSON(t *testing.T) {
	const doc = `{"a":{"b":{"s":"x","n":1.5,"t":true,"f":false,"z":0,"e":"","nul":null,"obj":{"k":[1,{"d":2}]},
		"arr":[{"c":1},{"c":[2,3]},{"d":4}],"one":[{"c":{"d":5}}],"nest":[[{"c":6}],[{"c":7}]],"empty":[],"eo":{}}},
		"list":[{"b":{"s":"p"}},{"b":{"s":"q"}}]}`
	paths := []string{
		`a.b`, `a.b.s`, `a.b.n`, `a.b.t`, `a.b.f`, `a.b.z`, `a.b.e`, `a.b.nul`, `a.b.nul.x`, `a.b.obj`, `a.b.obj.k`,
		`a.b.obj.k.d`, `a.b.arr`, `a.b.arr.c`, `a.b.arr.d`, `a.b.one.c`, `a.b.one.c.d`, `a.b.nest.c`, `a.b.empty`,
		`a.b.empty.x`, `a.b.eo`, `a.b.eo.x`, `a.missing`, `a.missing.s`, `missing.b.s`, `a.b.s.x`, `a.b.n.x`,
		`list.b`, `list.b.s`, `a.b.missing`, `a.b.one`, `a.b.nest`, `a.list`, `a.b.arr.c.x`, `a.b.one.c.d.x`, `a.b.nest.c.x`,
		`a.b.obj.k.d.x`, `a.b.empty.x.y`,
	}
	forms := []string{`%s`, `[%s]`, `$type(%s)`, `$count(%s)`, `$exists(%s)`, `%s ? 1 : 2`, `($v := %s; $v)`, `{"v": %s}`, `$id(%s)`}
	env := gnata.NewCustomEnvironment(map[string]gnata.CustomFunc{
		"id": func(args []any, _ any) (any, error) { return args[0], nil },
	})
	ctx := context.Background()
	for _, path := range paths {
		for _, form := range forms {
			src := fmt.Sprintf(form, path)
			t.Run(src, func(t *testing.T) {
				e, err := gnata.Compile(src)
				if err != nil {
					t.Fatal(err)
				}
				var data any
				if err := json.Unmarshal([]byte(doc), &data); err != nil {
					t.Fatal(err)
				}
				want, wantErr := e.EvalBytesWithCustomEnvironmentAndVars(ctx, json.RawMessage(doc), env, nil)
				got, gotErr := e.EvalWithCustomEnvironmentAndVars(ctx, data, env, nil)
				if (wantErr == nil) != (gotErr == nil) {
					t.Fatalf("Eval gave error %v, EvalBytes %v", gotErr, wantErr)
				}
				if g, w := marshalResult(t, got), marshalResult(t, want); g != w {
					t.Fatalf("Eval gave %s, EvalBytes %s", g, w)
				}
			})
		}
	}
}

// filterKept are calls of $filter with a lambda, written with %s for the
// array filtered, whose caller reads the items kept in a different way
// each: a next step, a function that looks at their shape, one that reads
// them whole, a custom function, or nothing but the result.
var filterKept = []string{
	`$filter(%s, function($p) { $p.age > 1 })`,
	`$filter(%s, function($p) { $p.age > 1 }).name`,
	`$filter(%s, function($p) { $p.age > 1 }).tags`,
	`$filter(%s, function($p) { $p.age > 1 }).home.city`,
	`$filter(%s, function($p) { $p.age > 1 }).pets.kind`,
	`$filter(%s, function($p) { $p.age > 1 }).pets[legs > 2].kind`,
	`$filter(%s, function($p) { $p.age > 1 }).*`,
	`$filter(%s, function($p) { $p.age > 1 }).**`,
	`$filter(%s, function($p) { $p.age > 1 }).home`,
	`$filter(%s, function($p) { $p.age > 1 }).(age + 1)`,
	`$filter(%s, function($p) { $p.age > 1 }).$string()`,
	`$filter(%s, function($p) { $p.age > 1 }).$id($)`,
	`$filter(%s, function($p) { $p.age > 1 }).$id(home).city`,
	`$filter(%s, function($p) { $p.age > 1 }).{"n": name, "t": tags}`,
	`$filter(%s, function($p) { $p.age > 1 }).[name, home]`,
	`$filter(%s, function($p) { $p.age > 1 }).name.$uppercase()`,
	`$filter(%s, function($p) { $p.age > 1 }).name[0]`,
	`$filter(%s, function($p) { $p.age > 1 })[0].name`,
	`$filter(%s, function($p) { $p.age > 1 })[0]`,
	`$filter(%s, function($p) { $p.age > 1 })[name = "c"].home`,
	`$filter(%s, function($p) { $p.age > 1 }).name[]`,
	`$filter(%s, function($p) { $p.age > 2 }).name`,
	`$filter(%s, function($p) { $p.age > 2 }).home`,
	`$filter(%s, function($p) { $p.age > 2 })`,
	`$filter(%s, function($p) { $p.age > 9 }).name`,
	`$filter(%s, function($p) { $p.age > 9 })`,
	`$filter(%s, function($p, $i) { $i = 1 }).pets`,
	`$filter(%s, function($p, $i, $a) { $count($a) > $i }).name`,
	`$filter(%s, $exists).name`,
	`$filter(%s, $id).home`,
	`$filter(%s, function($p) { $id($p).age > 1 }).home`,
	`$filter(%s, function($p) { $big($p.home) }).home`,
	`$count($filter(%s, function($p) { $p.age > 1 }))`,
	`$type($filter(%s, function($p) { $p.age > 1 }))`,
	`$exists($filter(%s, function($p) { $p.age > 2 }))`,
	`$keys($filter(%s, function($p) { $p.age > 2 }))`,
	`$count($keys($filter(%s, function($p) { $p.age > 1 })))`,
	`$lookup($filter(%s, function($p) { $p.age > 1 }), "home")`,
	`$string($filter(%s, function($p) { $p.age > 2 }).home)`,
	`$sum($filter(%s, function($p) { $p.age > 1 }).age)`,
	`$append($filter(%s, function($p) { $p.age > 1 }), [1])`,
	`$reverse($filter(%s, function($p) { $p.age > 1 }))`,
	`$sort($filter(%s, function($p) { $p.age > 1 }), function($a, $b) { $a.age < $b.age }).name`,
	`$map($filter(%s, function($p) { $p.age > 1 }), function($p) { $p.home.city })`,
	`$map($filter(%s, function($p) { $p.age > 1 }), $id)`,
	`$filter($filter(%s, function($p) { $p.age > 0 }), function($p) { $p.age > 1 }).home`,
	`$id($filter(%s, function($p) { $p.age > 1 }))`,
	`$id($filter(%s, function($p) { $p.age > 2 })).home.city`,
	`$big($filter(%s, function($p) { $p.age > 2 }))`,
	`[$filter(%s, function($p) { $p.age > 1 })]`,
	`{"kept": $filter(%s, function($p) { $p.age > 1 })}`,
	`($k := $filter(%s, function($p) { $p.age > 1 }); $k.name)`,
	`($k := $filter(%s, function($p) { $p.age > 1 }); $k)`,
	`($k := $filter(%s, function($p) { $p.age > 1 }); $k[0] = $k[0])`,
	`$filter(%s, function($p) { $p.age > 1 }) ~> $count()`,
	`$filter(%s, function($p) { $p.age > 1 }) ~> $map(function($p) { $p.tags })`,
	`$filter(%s, function($p) { $p.age > 1 }) = $filter(%s, function($p) { $p.age > 1 })`,
	`$filter(%s, function($p) { $p.age > 2 }) ? "y" : "n"`,
	`$filter(%s, function($p) { $p.age > 2 }) in [%s]`,
	`$filter(%s, function($p) { $p.age > 1 }).name & "!"`,
	`$filter(%s, function($p) { $p.age > 1 })^(>age).name`,
	`$filter(%s, function($p) { $p.age > 1 }){name: home.city}`,
	`$filter(%s, function($p) { $p.age > 1 })#$i.{"i": $i, "h": home}`,
	`$filter(%s, function($p) { $p.age > 1 })@$p.$p.home`,
	`(function($f) { $f(%s, function($p) { $p.age > 1 }).home })($filter)`,
	`$filter(?, function($p) { $p.age > 1 })(%s).home`,
}

// TestEvalGoValuesFilterKeptAsJSON requires of $filter, which leaves the
// items it keeps unread when its caller reads no further than their shape,
// the result decoded JSON gives, whatever reads the items next.
func TestEvalGoValuesFilterKeptAsJSON(t *testing.T) {
	checkPeopleAsJSON(t, filterKept)
}

// unreadContexts are expressions, written with %s for an array of people,
// that take a value some other part reads: what $lookup finds, read by a
// next step or a function, and the context of a block that is a path's
// step, read by the block's expressions.
var unreadContexts = []string{
	`$lookup(%s[0], "home")`,
	`$lookup(%s[0], "home").city`,
	`$lookup(%s[0], "home").zip`,
	`$lookup(%s[0], "home").*`,
	`$lookup(%s[0], "home").**`,
	`$lookup(%s[1], "pets").kind`,
	`$lookup(%s[1], "pets")[legs > 2].kind`,
	`$lookup(%s[1], "pets")[0]`,
	`$lookup(%s[2], "tags")`,
	`$lookup(%s[0], "nope")`,
	`$lookup(%s[0], "nope").x`,
	`$lookup(%s, "home").city`,
	`$lookup(%s, "home")`,
	`$lookup(%s, "tags")`,
	`$count($lookup(%s[1], "pets"))`,
	`$type($lookup(%s[0], "home"))`,
	`$count($keys($lookup(%s[0], "home")))`,
	`$string($lookup(%s[0], "home"))`,
	`$id($lookup(%s[0], "home"))`,
	`$id($lookup(%s[0], "home")).zip`,
	`$big($lookup(%s[0], "home"))`,
	`[$lookup(%s[0], "home")]`,
	`{"h": $lookup(%s[0], "home")}`,
	`($h := $lookup(%s[0], "home"); $h.zip)`,
	`($h := $lookup(%s[0], "home"); $h)`,
	`$lookup(%s[0], "home") = $lookup(%s[0], "home")`,
	`$lookup(%s[0], "home") ? "y" : "n"`,
	`$lookup(%s[1], "pets") ~> $count()`,
	`$lookup($lookup(%s[0], "home"), "zip")`,
	`$lookup(%s[0], "home").(zip)`,
	`$lookup(%s[0], "home").$string()`,
	`$map($lookup(%s[1], "pets"), function($p) { $p.kind })`,
	`$filter($lookup(%s[1], "pets"), function($p) { $p.legs > 2 }).kind`,
	`%s.(name)`,
	`%s.(home)`,
	`%s.(home.zip)`,
	`%s.(home).city`,
	`%s.(home).zip`,
	`%s.($)`,
	`%s.($).home`,
	`%s.($string($))`,
	`%s.($string())`,
	`%s.($.pets)`,
	`%s.(pets.kind)`,
	`%s.(age + 1)`,
	`%s.(1)`,
	`[1, "a", %s[0].age, %s[0].tags, %s[0], null, true].($type($))`,
	`{"mixed": [%s[0].age, %s[0].tags, %s[0], %s]}.mixed.($type($))`,
	`{"mixed": [%s[0].age, %s[0].tags, %s[0], %s]}.mixed.($)`,
	`%s.($count(tags))`,
	`%s.($id($))`,
	`%s.($id($).home)`,
	`%s.($big($))`,
	`%s.([name, tags])`,
	`%s.({"t": tags, "s": $})`,
	`%s.(tags)`,
	`%s.(*)`,
	`%s.(**)`,
	`%s.($count($keys($)))`,
	`%s.($type(home))`,
	`%s.($x := home; $x.zip)`,
	`%s.($x := $; $x)`,
	`%s.(tags; home)`,
	`%s.(age > 1 ? home : tags)`,
	`%s.(age > 1 ? $ : 0)`,
	`%s[0].(home)`,
	`%s[0].($)`,
	`%s[age > 1].($)`,
	`%s.pets.(kind)`,
	`%s.pets.($)`,
	`%s.home.($)`,
	`%s.home.(zip)`,
	`%s.home.($string())`,
	`%s.home.(zip).$string()`,
	`%s.(function($x) { $x.home }($))`,
	`%s.($sort(tags))`,
	`%s.($reverse(pets))`,
	`%s.($append(tags, home.zip))`,
	`%s.($)[age > 1].home`,
	`%s.(pets)[0]`,
	`%s.(home){city: zip}`,
	`%s.($ = $)`,
	`%s.($merge([$, {"x": 1}]))`,
	`%s.($){name: $}`,
	`%s.(home)^(city).zip`,
	`%s.($)^(>age).name`,
	`%s.(pets).(legs)`,
	`%s.(pets).($)`,
	`%s.(pets.(kind & "!"))`,
	`%s.(home.(zip))`,
	`$count(%s.(home))`,
	`$sum(%s.(age))`,
	`$sum(%s.age)`,
	`$max(%s.home.zip)`,
	`$join(%s.name)`,
	`$join(%s.tags, ",")`,
	`[%s.age]`,
	`$string(%s.(home))`,
	`$id(%s.(home))`,
	`$map(%s.(home), function($h) { $h.city })`,
}

// TestEvalGoValuesUnreadContextsAsJSON requires of a value left for
// another part of the expression to read, what $lookup finds or the
// context of a block step, the result decoded JSON gives.
func TestEvalGoValuesUnreadContextsAsJSON(t *testing.T) {
	checkPeopleAsJSON(t, unreadContexts)
}

// checkPeopleAsJSON evaluates each of forms, with %s an array of people
// taken from the input or from a variable, on typed Go values and on the
// same values as encoding/json decodes them, and requires the same result.
func checkPeopleAsJSON(t *testing.T, forms []string) {
	t.Helper()
	const doc = `{"people":[
		{"name":"a","age":1,"tags":["x"],"home":{"city":"p","zip":[1,2]},"pets":[{"kind":"cat","legs":4}]},
		{"name":"b","age":2,"tags":["y","z"],"home":{"city":"q","zip":[3]},"pets":[{"kind":"bird","legs":2},{"kind":"dog","legs":4}]},
		{"name":"c","age":3,"tags":[],"home":{"city":"r","zip":[]},"pets":[]}]}`
	env := gnata.NewCustomEnvironment(map[string]gnata.CustomFunc{
		"id":  func(args []any, _ any) (any, error) { return args[0], nil },
		"big": func(args []any, _ any) (any, error) { return args[0] != nil, nil },
	})
	ctx := context.Background()
	for _, form := range forms {
		for _, arr := range []string{`people`, `$.people`, `$people`, `$doc.people`} {
			src := strings.ReplaceAll(form, `%s`, arr)
			t.Run(src, func(t *testing.T) {
				e, err := gnata.Compile(src)
				if err != nil {
					t.Fatal(err)
				}
				var data map[string]any
				if err := json.Unmarshal([]byte(doc), &data); err != nil {
					t.Fatal(err)
				}
				typed, _ := typedGoValue(data).(map[string]any)
				want, wantErr := e.EvalWithCustomEnvironmentAndVars(ctx, data, env, map[string]any{"people": data["people"], "doc": data})
				got, gotErr := e.EvalWithCustomEnvironmentAndVars(ctx, typed, env, map[string]any{"people": typed["people"], "doc": typed})
				if (wantErr == nil) != (gotErr == nil) || wantErr != nil && code(wantErr) != code(gotErr) {
					t.Fatalf("typed values gave error %v, decoded JSON %v", gotErr, wantErr)
				}
				if !sameJSON(want, got) {
					t.Fatalf("typed values gave %v, decoded JSON %v", got, want)
				}
			})
		}
	}
}

// TestEvalGoValuesBlockStepReadsItems requires a block that is a path's
// step to read each item of an array of the caller's values, which the
// step before it leaves unread.
func TestEvalGoValuesBlockStepReadsItems(t *testing.T) {
	data := map[string]any{"anys": []any{1, "s", []string{"a"}, map[string]int{"n": 2}, nil, int8(3), true, []any{4}}}
	testCases := []struct {
		desc, expr, want string
	}{
		{"type", `anys.($type($))`, `["number","string","array","object","null","number","boolean","array"]`},
		{"value", `anys.($)`, `[1,"s","a",{"n":2},null,3,true,4]`},
		{"sum", `anys[$type($) = "number"].($ + 1)`, `[2,4]`},
		{"field", `anys.(n)`, `2`},
		{"nested", `$.($.anys).($type($))`, `["number","string","array","object","null","number","boolean","array"]`},
	}
	for _, tC := range testCases {
		t.Run(tC.desc, func(t *testing.T) {
			e, err := gnata.Compile(tC.expr)
			if err != nil {
				t.Fatal(err)
			}
			got, err := e.Eval(context.Background(), data)
			if err != nil {
				t.Fatal(err)
			}
			if g := marshalResult(t, got); g != tC.want {
				t.Fatalf("got %s, want %s", g, tC.want)
			}
		})
	}
}
