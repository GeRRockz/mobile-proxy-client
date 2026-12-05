package main

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"
)

func TestMemStatsJSON(t *testing.T) {
	raw := memStatsJSON()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("memStatsJSON must be valid JSON: %v", err)
	}
	for _, key := range []string{"heapAlloc", "heapSys", "sys", "numGC", "goroutines"} {
		if _, ok := m[key]; ok {
			continue
		}
		t.Fatalf("missing key %s in %s", key, raw)
	}
}

// TestMemStatsDiagLine: форматирование периодического mem-лога —
// "mem-stats: alloc=12.3MB sys=45.6MB gc=7 goroutines=123"; WARN только
// при Alloc > 32МБ (граница — без предупреждения).
func TestMemStatsDiagLine(t *testing.T) {
	ms := func(alloc, sys uint64, gc uint32) *runtime.MemStats {
		return &runtime.MemStats{Alloc: alloc, Sys: sys, NumGC: gc}
	}
	cases := []struct {
		name       string
		m          *runtime.MemStats
		goroutines int
		want       string
	}{
		{"normal", ms(12.5*(1<<20), 45.5*(1<<20), 7), 123,
			"mem-stats: alloc=12.5MB sys=45.5MB gc=7 goroutines=123"},
		{"zeroes", ms(0, 0, 0), 0,
			"mem-stats: alloc=0.0MB sys=0.0MB gc=0 goroutines=0"},
		{"warn", ms(40*(1<<20), 48*(1<<20), 12), 50,
			"mem-stats: alloc=40.0MB sys=48.0MB gc=12 goroutines=50 WARN: alloc above 32MB"},
	}
	for _, tc := range cases {
		if got := memStatsDiagLine(tc.m, tc.goroutines); got != tc.want {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}

	// граница 32МБ: ровно — без WARN, +1 байт — WARN
	if got := memStatsDiagLine(ms(memWarnAlloc, 0, 0), 1); !strings.HasSuffix(got, "goroutines=1") {
		t.Errorf("exactly 32MB must not warn: %q", got)
	}
	if got := memStatsDiagLine(ms(memWarnAlloc+1, 0, 0), 1); !strings.Contains(got, "WARN: alloc above 32MB") {
		t.Errorf("32MB+1B must warn: %q", got)
	}
}
