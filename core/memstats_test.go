package main

import (
	"encoding/json"
	"testing"
)

func TestMemStatsJSON(t *testing.T) {
	raw := memStatsJSON()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("memStatsJSON must be valid JSON: %v", err)
	}
	for _, key := range []string{"heapAlloc", "heapSys", "sys", "numGC", "goroutines"} {
		if _, ok := m[key]; !ok {
			t.Fatalf("missing key %s in %s", key, raw)
		}
	}
}
