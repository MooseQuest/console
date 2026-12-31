package status

import (
	"math"
	"strings"
	"testing"
)

func TestValidateValues(t *testing.T) {
	many := func(n int) map[string]float64 {
		m := map[string]float64{}
		for i := 0; i < n; i++ {
			m["v"+strings.Repeat("a", i)] = 1
		}
		return m
	}
	tests := []struct {
		name   string
		values map[string]float64
		unit   string
		ok     bool
	}{
		{"none", nil, "", true},
		{"empty map", map[string]float64{}, "", true},
		{"one", map[string]float64{"queue_depth": 3}, "jobs", true},
		{"no unit", map[string]float64{"x": 1}, "", true},
		{"16 entries", many(16), "", true},
		{"17 entries", many(17), "", false},
		{"name 64 chars", map[string]float64{"a" + strings.Repeat("b", 63): 1}, "", true},
		{"name 65 chars", map[string]float64{"a" + strings.Repeat("b", 64): 1}, "", false},
		{"name digit first", map[string]float64{"1a": 1}, "", false},
		{"name underscore first", map[string]float64{"_a": 1}, "", false},
		{"name uppercase", map[string]float64{"Abc": 1}, "", false},
		{"name dot", map[string]float64{"a.b": 1}, "", false},
		{"name dash", map[string]float64{"a-b": 1}, "", false},
		{"name empty", map[string]float64{"": 1}, "", false},
		{"negative and zero", map[string]float64{"a": -1.5, "b": 0}, "", true},
		{"NaN", map[string]float64{"a": math.NaN()}, "", false},
		{"+Inf", map[string]float64{"a": math.Inf(1)}, "", false},
		{"-Inf", map[string]float64{"a": math.Inf(-1)}, "", false},
		{"unit 16 runes", map[string]float64{"a": 1}, strings.Repeat("\u00e9", 16), true},
		{"unit 17 runes", map[string]float64{"a": 1}, strings.Repeat("\u00e9", 17), false},
		{"unit control char", map[string]float64{"a": 1}, "ms\n", false},
		{"unit without values", nil, "ms", false},
		{"unit with empty values", map[string]float64{}, "ms", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateValues(tc.values, tc.unit)
			if (err == nil) != tc.ok {
				t.Fatalf("ValidateValues err = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}
