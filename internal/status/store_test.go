package status

import (
	"strings"
	"testing"
	"time"
)

func TestEmptyStoreReportsNoReport(t *testing.T) {
	s := (&Store{}).Get()
	if s.LoadError != NoReport || !s.Stale || s.Doc != nil {
		t.Fatalf("empty store = %+v", s)
	}
}

func TestStoreAgesByCollectorTimestamp(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	st := &Store{Now: func() time.Time { return now }}
	st.Put(&Document{SchemaVersion: SchemaVersion, GeneratedAt: now.Add(-3 * time.Minute).Unix()})
	if s := st.Get(); s.Stale || s.Age != 3*time.Minute || s.SchemaMismatch {
		t.Fatalf("fresh doc = %+v", s)
	}
	// A collector that keeps re-sending an old document (gathering has failed)
	// must still turn stale: age comes from generated_at, not receive time.
	now = now.Add(20 * time.Minute)
	if s := st.Get(); !s.Stale {
		t.Fatalf("23-minute-old doc should be stale: %+v", s)
	}
}

func TestFutureTimestampIsFresh(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	s := Fresh(&Document{SchemaVersion: SchemaVersion, GeneratedAt: now.Unix() + 30}, now)
	if s.Age != 0 || s.Stale {
		t.Fatalf("skewed doc = %+v", s)
	}
}

func TestSchemaMismatchFlagged(t *testing.T) {
	s := Fresh(&Document{SchemaVersion: 1, GeneratedAt: 1}, time.Unix(2, 0))
	if !s.SchemaMismatch {
		t.Fatal("schema 1 should be flagged")
	}
}

func TestDecode(t *testing.T) {
	good := `{"schema_version":2,"generated_at":1700000000,"hostname":"h","raid":{"present":true},"capacity":[{"mount":"/","label":"Boot"}]}`
	d, err := Decode(strings.NewReader(good))
	if err != nil || d.Hostname != "h" || d.Capacity[0].Label != "Boot" {
		t.Fatalf("good doc: %v %+v", err, d)
	}
	for name, body := range map[string]string{
		"not json":     `nope`,
		"no schema":    `{"generated_at":1}`,
		"no timestamp": `{"schema_version":2}`,
		"trailing":     good + good,
		"long host":    `{"schema_version":2,"generated_at":1,"hostname":"` + strings.Repeat("a", 300) + `"}`,
	} {
		if _, err := Decode(strings.NewReader(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
