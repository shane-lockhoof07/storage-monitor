package demo

import (
	"testing"
	"time"
)

func TestScenarios(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	for _, name := range Scenarios {
		s := Snapshot(name, now)
		switch name {
		case "waiting":
			if s.LoadError == "" {
				t.Errorf("waiting: no LoadError")
			}
			continue
		case "stale":
			if !s.Stale {
				t.Errorf("stale: not stale")
			}
		default:
			if s.Stale || s.SchemaMismatch {
				t.Errorf("%s: stale=%v mismatch=%v", name, s.Stale, s.SchemaMismatch)
			}
		}
		if got := s.Doc.RAID.Status; (name == "healthy" || name == "stale") != (got == "clean") {
			t.Errorf("%s: raid status %q", name, got)
		}
	}
	// Scenarios must not share state: degrading one leaves the next healthy.
	Snapshot("degraded", now)
	if d := Snapshot("healthy", now).Doc; !d.RAID.Members[1].Healthy || d.Drives[1].Health != "ok" {
		t.Error("healthy scenario was mutated by degraded")
	}
	if Valid("nope") || !Valid("rebuilding") {
		t.Error("Valid")
	}
}
