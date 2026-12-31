package core

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCheckJSONOmitsEmptyValuesAndUnit(t *testing.T) {
	b, err := json.Marshal(Check{Component: "api"})
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); strings.Contains(s, "values") || strings.Contains(s, "unit") {
		t.Fatalf("empty check JSON = %s, want no values or unit", s)
	}
	b, _ = json.Marshal(Check{Component: "api", Values: map[string]float64{"a": 1}, Unit: "ms"})
	if s := string(b); !strings.Contains(s, `"values":{"a":1}`) || !strings.Contains(s, `"unit":"ms"`) {
		t.Fatalf("check JSON = %s", s)
	}
}
