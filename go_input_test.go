package gnata_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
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
	case !gnata.DeepEqual(want, got):
		t.Errorf("Go values differ in result:\n  expr: %s\n  want: %v\n  got:  %v", src, want, got)
	}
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

// Integers become json.Number, as EvalBytes decodes them, and print as the
// integers they are.
func TestEvalGoValuesIntegerResult(t *testing.T) {
	expr, err := gnata.Compile(`$t`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := expr.EvalWithVars(context.Background(), nil, map[string]any{"t": int64(1714471872)})
	if err != nil {
		t.Fatal(err)
	}
	if got != json.Number("1714471872") {
		t.Fatalf("got %#v, want json.Number(\"1714471872\")", got)
	}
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
	for _, src := range []string{`a`, `$`, `b.c.d`, `a[0].n + b.c.d`} {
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

// A value under a field the expression doesn't read is never converted,
// when the expression names every field it reads.
func TestEvalGoValuesConvertsOnlyWhatIsRead(t *testing.T) {
	testCases := []struct {
		expr    string
		convert bool
	}{
		{expr: `order.status`},
		{expr: `order[status = "x"].id`},
		{expr: `$count(order)`},
		{expr: `history.big`, convert: true},
		{expr: `$keys($)`, convert: true},
		{expr: `$string($)`, convert: true},
		{expr: `*.big`, convert: true},
		{expr: `order.status & $v`, convert: true}, // a variable may be a function reading the input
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
		})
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
