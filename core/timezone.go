package main

import (
	"time"
	_ "time/tzdata"
)

// applyLocalTimezone задаёт time.Local по IANA-имени (например Europe/Moscow).
// На iOS Go жёстко ставит time.Local=UTC (zoneinfo_ios.go) и не читает TZ,
// поэтому зона передаётся явно из Swift TimeZone.current. База зон встроена
// через time/tzdata, так как в контейнере iOS нет /usr/share/zoneinfo.
func applyLocalTimezone(name string) bool {
	if name == "" {
		return false
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return false
	}
	time.Local = loc
	return true
}
