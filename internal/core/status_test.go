package core

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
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

func TestCheckJSONObservedAt(t *testing.T) {
	b, _ := json.Marshal(Check{Component: "api"})
	if strings.Contains(string(b), "observed_at") {
		t.Fatalf("empty check JSON = %s, want no observed_at", b)
	}
	at := time.Date(2026, 6, 1, 11, 0, 0, 0, time.UTC)
	b, _ = json.Marshal(Check{Component: "api", ObservedAt: &at})
	if !strings.Contains(string(b), `"observed_at":"2026-06-01T11:00:00Z"`) {
		t.Fatalf("check JSON = %s", b)
	}
}
