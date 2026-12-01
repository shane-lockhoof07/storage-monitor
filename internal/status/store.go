package status

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// MaxBytes caps an ingested document. A real one is about 10 KB.
const MaxBytes = 256 << 10

// StaleAfter is how old a document may be before the UI marks it stale.
// The collector gathers every 5 minutes; 12 gives two missed runs of slack
// before crying wolf, while still catching a dead collector quickly.
const StaleAfter = 12 * time.Minute

// NoReport is the LoadError shown before the collector's first report.
const NoReport = "No report from the host collector yet."

// Snapshot is a document plus freshness metadata derived at read time.
type Snapshot struct {
	Doc *Document

	// Age is how long ago the collector generated this document.
	Age time.Duration
	// Stale is true when the collector has likely stopped. A stale document
	// must be surfaced prominently: silently showing a 40-minute-old "all
	// clear" while a drive is failing is the worst outcome for this app.
	Stale bool
	// LoadError is set when there is no usable document at all.
	LoadError string
	// SchemaMismatch is set when the collector sent a version this build does
	// not understand, so fields may be missing or misread.
	SchemaMismatch bool
}

// Store holds the latest document the collector sent. Nothing is persisted:
// the collector re-sends every 30 seconds, so a restarted pod has data again
// almost at once.
type Store struct {
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu  sync.RWMutex
	doc *Document
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Put replaces the latest document.
func (s *Store) Put(d *Document) {
	s.mu.Lock()
	s.doc = d
	s.mu.Unlock()
}

// Get returns the current snapshot. It never returns nil: with no document it
// returns one carrying LoadError, so the page can say so plainly.
func (s *Store) Get() *Snapshot {
	s.mu.RLock()
	d := s.doc
	s.mu.RUnlock()
	if d == nil {
		return &Snapshot{LoadError: NoReport, Stale: true}
	}
	return Fresh(d, s.now())
}

// Fresh wraps a document with its age and staleness as of now.
func Fresh(d *Document, now time.Time) *Snapshot {
	out := &Snapshot{Doc: d, SchemaMismatch: d.SchemaVersion != SchemaVersion}
	if d.GeneratedAt <= 0 {
		out.Stale = true
		return out
	}
	out.Age = now.Sub(time.Unix(d.GeneratedAt, 0))
	if out.Age < 0 {
		// Clock skew between collector and app; treat as fresh rather than
		// reporting a negative age.
		out.Age = 0
	}
	out.Stale = out.Age > StaleAfter
	return out
}

// Decode reads and checks one collector document. The caller limits the size.
func Decode(r io.Reader) (*Document, error) {
	var d Document
	dec := json.NewDecoder(r)
	if err := dec.Decode(&d); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("trailing data")
	}
	switch {
	case d.SchemaVersion <= 0:
		return nil, errors.New("missing schema_version")
	case d.GeneratedAt <= 0:
		return nil, errors.New("missing generated_at")
	case len(d.Hostname) > 253:
		return nil, errors.New("hostname too long")
	case len(d.Drives) > 64, len(d.Capacity) > 64, len(d.Errors) > 200:
		return nil, fmt.Errorf("too many entries")
	}
	return &d, nil
}
