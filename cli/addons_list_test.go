package main

import (
	"fmt"
	"testing"
)

func TestAddonsWithOneNameAreListedWithTheirID(t *testing.T) {
	one := addonRow{name: "redis-a", typ: "redis", attachment: "RED", id: "id-1"}
	two := addonRow{name: "redis-b", typ: "redis", attachment: "TEAL", id: "id-2"}
	if got, want := fmt.Sprint(addonTable([]addonRow{one, two})), "[[NAME TYPE ATTACHMENT] [redis-a redis RED] [redis-b redis TEAL]]"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
	two.name = "redis-a"
	other := addonRow{name: "scheduler", typ: "scheduler"}
	if got, want := fmt.Sprint(addonTable([]addonRow{one, two, other})), "[[NAME TYPE ATTACHMENT ID] [redis-a redis RED id-1] [redis-a redis TEAL id-2] [scheduler scheduler ]]"; got != want {
		t.Errorf("%s, want %s", got, want)
	}
}
