package main

import (
	"testing"
	"time"
)

func TestApplyLocalTimezone(t *testing.T) {
	orig := time.Local
	defer func() { time.Local = orig }()

	if !applyLocalTimezone("Europe/Moscow") {
		t.Fatal("expected Europe/Moscow to load")
	}
	utc := time.Date(2026, 12, 24, 22, 40, 0, 0, time.UTC)
	if got := utc.In(time.Local).Format("2006-01-02 15:04"); got != "2026-12-25 01:40" {
		t.Fatalf("expected 2026-12-25 01:40, got %s", got)
	}
	if applyLocalTimezone("No/Such_Zone") {
		t.Fatal("expected invalid zone to fail")
	}
}
