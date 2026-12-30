package proactive

import (
	"testing"
	"time"
)

func TestReCueScopeRequiresAValidVersion(t *testing.T) {
	now := time.Date(2026, 12, 30, 23, 0, 0, 0, time.Local)
	soon := now.Add(time.Hour)
	svc := New(nil, nil, nil)
	active := svc.WithReCue(ReCue{OnlyKind: "deploy", Version: 5})
	ordinary := Event{Kind: "social"}
	if svc.recue.excludes(ordinary, 5, now) || active.recue.excludes(ordinary, 4, now) || !active.recue.excludes(ordinary, 5, now) {
		t.Fatal("mode or version")
	}
	for _, e := range []Event{{Kind: "deploy"}, {Kind: "social", Urgent: true}, {Kind: "calendar_cancelled", OccursAt: &soon}, {}} {
		if active.recue.excludes(e, 5, now) {
			t.Fatal("unexpected exclusion")
		}
	}
}
