package argutil_test

import (
	"encoding/json"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/LazyGreed/gemini-harness/internal/argutil"
)

func TestStrAndParseStr(t *testing.T) {
	args := map[string]any{
		"name":  "alpha",
		"empty": "",
		"count": 5,
		"nil":   nil,
	}

	if got := argutil.Str(args, "name", "def"); got != "alpha" {
		t.Fatalf("Str(name) = %q, want alpha", got)
	}
	if got := argutil.Str(args, "empty", "def"); got != "" {
		t.Fatalf("Str(empty) = %q, want empty", got)
	}
	if got := argutil.Str(args, "missing", "def"); got != "def" {
		t.Fatalf("Str(missing) = %q, want def", got)
	}
	if got := argutil.Str(args, "count", "def"); got != "def" {
		t.Fatalf("Str(count) = %q, want def", got)
	}
	if got := argutil.Str(nil, "name", "def"); got != "def" {
		t.Fatalf("Str(nil map) = %q, want def", got)
	}

	if got, err := argutil.ParseStr(args, "name", "def"); err != nil || got != "alpha" {
		t.Fatalf("ParseStr(name) = (%q, %v)", got, err)
	}
	if got, err := argutil.ParseStr(args, "nil", "def"); err != nil || got != "def" {
		t.Fatalf("ParseStr(nil) = (%q, %v)", got, err)
	}
	if _, err := argutil.ParseStr(args, "count", "def"); err == nil {
		t.Fatal("ParseStr(count) expected error, got nil")
	}
}

func TestBoolAndParseBool(t *testing.T) {
	args := map[string]any{
		"yes": true,
		"no":  false,
		"str": "true",
		"nil": nil,
	}

	if !argutil.Bool(args, "yes", false) {
		t.Fatal("Bool(yes) = false, want true")
	}
	if argutil.Bool(args, "no", true) {
		t.Fatal("Bool(no) = true, want false")
	}
	if !argutil.Bool(args, "str", true) {
		t.Fatal("Bool(str) = false, want default true")
	}

	if got, err := argutil.ParseBool(args, "no", true); err != nil || got {
		t.Fatalf("ParseBool(no) = (%v, %v)", got, err)
	}
	if got, err := argutil.ParseBool(args, "nil", true); err != nil || !got {
		t.Fatalf("ParseBool(nil) = (%v, %v)", got, err)
	}
	if _, err := argutil.ParseBool(args, "str", false); err == nil {
		t.Fatal("ParseBool(str) expected error, got nil")
	}
}

func TestIntAndJSONNumber(t *testing.T) {
	cases := []struct {
		name string
		raw  any
		def  int
		lo   int
		hi   int
		want int
	}{
		{"int in range", 42, 10, 1, 100, 42},
		{"int64 in range", int64(77), 10, 1, 100, 77},
		{"int32 in range", int32(33), 10, 1, 100, 33},
		{"float64 in range", float64(19.9), 10, 1, 100, 19},
		{"float32 in range", float32(15.2), 10, 1, 100, 15},
		{"json number int", json.Number("85"), 10, 1, 100, 85},
		{"json number padded", json.Number(" 25 "), 10, 1, 100, 25},
		{"json number integral float", json.Number("42.0"), 10, 1, 100, 42},
		{"json number clamped low", json.Number("-5"), 10, 1, 100, 1},
		{"json number clamped high", json.Number("500"), 10, 1, 100, 100},
		{"json number huge positive clamped", json.Number("99999999999999999999999"), 10, 1, 100, 100},
		{"json number huge negative clamped", json.Number("-99999999999999999999999"), 10, 1, 100, 1},
		{"json number invalid falls back", json.Number("not-a-number"), 10, 1, 100, 10},
		{"json number empty falls back", json.Number(""), 10, 1, 100, 10},
		{"float NaN falls back", math.NaN(), 10, 1, 100, 10},
		{"float +Inf falls back", math.Inf(1), 10, 1, 100, 10},
		{"wrong type falls back", "42", 10, 1, 100, 10},
		{"missing key clamps def", nil, 0, 1, 100, 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var args map[string]any
			if tc.raw != nil {
				args = map[string]any{"k": tc.raw}
			}
			if got := argutil.Int(args, "k", tc.def, tc.lo, tc.hi); got != tc.want {
				t.Fatalf("Int = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestOptionalIntBoundsAndJSONNumber(t *testing.T) {
	cases := []struct {
		name   string
		args   map[string]any
		want   int
		wantOK bool
	}{
		{"missing key", map[string]any{}, 0, false},
		{"nil value", map[string]any{"k": nil}, 0, false},
		{"string value", map[string]any{"k": "60"}, 0, false},
		{"int value", map[string]any{"k": 60}, 60, true},
		{"int64 value", map[string]any{"k": int64(90)}, 90, true},
		{"json.Number int", map[string]any{"k": json.Number("60")}, 60, true},
		{"json.Number huge positive clamps", map[string]any{"k": json.Number("1e20")}, math.MaxInt, true},
		{"float64 huge positive clamps", map[string]any{"k": float64(1e20)}, math.MaxInt, true},
		{"float64 huge negative clamps", map[string]any{"k": float64(-1e20)}, math.MinInt, true},
		{"float64 NaN rejected", map[string]any{"k": math.NaN()}, 0, false},
		{"float64 +Inf rejected", map[string]any{"k": math.Inf(1)}, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := argutil.OptionalInt(tc.args, "k", math.MinInt, math.MaxInt)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("OptionalInt = (%d, %v), want (%d, %v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestInt64PrecisionAndUseNumberRoundTrip(t *testing.T) {
	payload := `{"limit": 25, "big": 9007199254740993, "ratio": 0.75}`
	dec := json.NewDecoder(strings.NewReader(payload))
	dec.UseNumber()

	var args map[string]any
	if err := dec.Decode(&args); err != nil {
		t.Fatalf("decode: %v", err)
	}

	if got := argutil.Int(args, "limit", 50, 1, 200); got != 25 {
		t.Fatalf("Int(limit) = %d, want 25", got)
	}
	// 2^53 + 1 cannot be represented accurately in float64; json.Number.Int64 preserves it.
	const wantBig int64 = 9007199254740993
	if got := argutil.Int64(args, "big", 0, 0, math.MaxInt64); got != wantBig {
		t.Fatalf("Int64(big) = %d, want %d", got, wantBig)
	}
	if got := argutil.Float64(args, "ratio", 0); got != 0.75 {
		t.Fatalf("Float64(ratio) = %v, want 0.75", got)
	}
}

func TestParseIntAndParseInt64Strict(t *testing.T) {
	if got, err := argutil.ParseInt(map[string]any{"n": json.Number("12")}, "n", 5, 1, 20); err != nil || got != 12 {
		t.Fatalf("ParseInt valid = (%d, %v)", got, err)
	}
	if got, err := argutil.ParseInt(map[string]any{"n": json.Number("12.0")}, "n", 5, 1, 20); err != nil || got != 12 {
		t.Fatalf("ParseInt 12.0 = (%d, %v)", got, err)
	}
	if got, err := argutil.ParseInt64(nil, "n", 7, 1, 20); err != nil || got != 7 {
		t.Fatalf("ParseInt64 missing = (%d, %v)", got, err)
	}

	badCases := []struct {
		name string
		args map[string]any
	}{
		{"fractional json.Number", map[string]any{"n": json.Number("12.5")}},
		{"fractional float64", map[string]any{"n": 12.5}},
		{"out of range high", map[string]any{"n": json.Number("21")}},
		{"out of range low", map[string]any{"n": json.Number("0")}},
		{"overflow int64", map[string]any{"n": json.Number("99999999999999999999")}},
		{"wrong type", map[string]any{"n": "12"}},
		{"NaN", map[string]any{"n": math.NaN()}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := argutil.ParseInt(tc.args, "n", 5, 1, 20); err == nil {
				t.Fatalf("ParseInt(%s) expected error, got nil", tc.name)
			}
		})
	}
}

func TestFloat64AndParseFloat64(t *testing.T) {
	args := map[string]any{
		"jn":   json.Number("3.5"),
		"f":    2.25,
		"i":    4,
		"nan":  math.NaN(),
		"inf":  math.Inf(-1),
		"text": "abc",
	}

	if got := argutil.Float64(args, "jn", 1.0); got != 3.5 {
		t.Fatalf("Float64(jn) = %v, want 3.5", got)
	}
	if got := argutil.Float64(args, "i", 1.0); got != 4.0 {
		t.Fatalf("Float64(i) = %v, want 4.0", got)
	}
	if got := argutil.Float64(args, "nan", 1.5); got != 1.5 {
		t.Fatalf("Float64(nan) = %v, want 1.5", got)
	}
	if got := argutil.Float64Range(args, "jn", 1.0, 0.0, 2.0); got != 2.0 {
		t.Fatalf("Float64Range = %v, want 2.0", got)
	}
	if _, err := argutil.ParseFloat64(args, "inf", 0); err == nil {
		t.Fatal("ParseFloat64(inf) expected error, got nil")
	}
	if _, err := argutil.ParseFloat64(args, "text", 0); err == nil {
		t.Fatal("ParseFloat64(text) expected error, got nil")
	}
	if got, err := argutil.ParseFloat64(args, "missing", 9.5); err != nil || got != 9.5 {
		t.Fatalf("ParseFloat64(missing) = (%v, %v)", got, err)
	}
}

func TestStrSliceAndParseStrSlice(t *testing.T) {
	src := []string{"a", "b"}
	args := map[string]any{
		"typed": src,
		"any":   []any{"x", 123, "y"},
		"bad":   "not-a-slice",
	}

	gotTyped := argutil.StrSlice(args, "typed")
	if !slices.Equal(gotTyped, []string{"a", "b"}) {
		t.Fatalf("StrSlice(typed) = %v", gotTyped)
	}
	gotTyped[0] = "mutated"
	if src[0] != "a" {
		t.Fatal("StrSlice mutated caller slice")
	}

	gotAny := argutil.StrSlice(args, "any")
	if !slices.Equal(gotAny, []string{"x", "y"}) {
		t.Fatalf("StrSlice(any) = %v, want [x y]", gotAny)
	}
	if got := argutil.StrSlice(args, "bad"); got != nil {
		t.Fatalf("StrSlice(bad) = %v, want nil", got)
	}

	if _, err := argutil.ParseStrSlice(args, "any"); err == nil {
		t.Fatal("ParseStrSlice(any) expected error for non-string item")
	}
	if _, err := argutil.ParseStrSlice(args, "bad"); err == nil {
		t.Fatal("ParseStrSlice(bad) expected error for non-slice")
	}
	if got, err := argutil.ParseStrSlice(args, "missing"); err != nil || got != nil {
		t.Fatalf("ParseStrSlice(missing) = (%v, %v)", got, err)
	}
}
