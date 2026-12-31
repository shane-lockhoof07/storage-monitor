package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"storage-monitor/internal/demo"
	"storage-monitor/internal/status"
)

// report is the demo's report with n times as many disks and mounts.
func report(n int) *status.Document {
	d := demo.Snapshot("healthy", time.Now()).Doc
	drives, mounts, links := d.Drives, d.Capacity, d.USB
	d.Drives, d.Capacity, d.USB = nil, nil, map[string]status.Link{}
	for i := range n {
		for _, dr := range drives {
			disk := fmt.Sprintf("%s%d", dr.Device[len("/dev/"):], i)
			d.USB[disk] = links[dr.Device[len("/dev/"):]]
			dr.Device = "/dev/" + disk
			d.Drives = append(d.Drives, dr)
		}
		for _, m := range mounts {
			m.Mount = fmt.Sprintf("%s%d", m.Mount, i)
			d.Capacity = append(d.Capacity, m)
		}
	}
	return d
}

func bench(b *testing.B, f func(*testing.B, *status.Document)) {
	for _, n := range []int{1, 10} {
		d := report(n)
		b.Run(fmt.Sprintf("disks=%d", len(d.Drives)), func(b *testing.B) {
			b.ReportAllocs()
			f(b, d)
		})
	}
}

func BenchmarkDashboard(b *testing.B) {
	bench(b, func(b *testing.B, d *status.Document) {
		st := &status.Store{}
		st.Put(d)
		srv, err := NewServer(StoreSource(st), quiet, "/storage", false)
		if err != nil {
			b.Fatal(err)
		}
		h := srv.Routes()
		req := httptest.NewRequest("GET", "/storage/", nil)
		for b.Loop() {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				b.Fatal(w.Code)
			}
			b.ReportMetric(float64(w.Body.Len()), "page-bytes")
		}
	})
}

func BenchmarkIngest(b *testing.B) {
	bench(b, func(b *testing.B, d *status.Document) {
		body, err := json.Marshal(d)
		if err != nil {
			b.Fatal(err)
		}
		h := IngestHandler(&status.Store{}, testToken, quiet)
		for b.Loop() {
			req := httptest.NewRequest("POST", "/api/ingest", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+testToken)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != http.StatusNoContent {
				b.Fatal(w.Code, w.Body)
			}
		}
	})
}
