package config

import (
	"strings"
	"testing"
)

func TestIngestMaxBatchEnv(t *testing.T) {
	for _, tc := range []struct {
		name    string
		val     string
		want    int
		wantErr bool
	}{
		{name: "unset defaults to 100", val: "", want: 100},
		{name: "blank defaults to 100", val: "  ", want: 100},
		{name: "explicit", val: "250", want: 250},
		{name: "padded", val: " 7 ", want: 7},
		{name: "min", val: "1", want: 1},
		{name: "max", val: "1000", want: 1000},
		{name: "above max clamps", val: "5000", want: 1000},
		{name: "zero clamps to 1", val: "0", want: 1},
		{name: "negative clamps to 1", val: "-4", want: 1},
		{name: "non-numeric", val: "many", wantErr: true},
		{name: "fractional", val: "1.5", wantErr: true},
		{name: "overflow", val: "99999999999999999999", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearAuthEnv(t)
			t.Setenv("CONSOLE_INGEST_MAX_BATCH", tc.val)
			c := FromEnv()
			err := c.Validate()
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "CONSOLE_INGEST_MAX_BATCH") {
					t.Fatalf("want error naming the variable, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if c.IngestMaxBatch != tc.want || c.EffectiveIngestMaxBatch() != tc.want {
				t.Fatalf("max batch = %d (effective %d), want %d", c.IngestMaxBatch, c.EffectiveIngestMaxBatch(), tc.want)
			}
		})
	}
}

func TestEffectiveIngestMaxBatchHandBuilt(t *testing.T) {
	if got := (Config{}).EffectiveIngestMaxBatch(); got != DefaultIngestMaxBatch {
		t.Errorf("zero Config = %d, want %d", got, DefaultIngestMaxBatch)
	}
	if got := (Config{IngestMaxBatch: 99999}).EffectiveIngestMaxBatch(); got != MaxIngestMaxBatch {
		t.Errorf("huge = %d", got)
	}
	if got := Default().IngestMaxBatch; got != DefaultIngestMaxBatch {
		t.Errorf("Default = %d", got)
	}
}
