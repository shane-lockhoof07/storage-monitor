package web

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"storage-monitor/internal/release"
	"storage-monitor/internal/status"
)

func TestNewRelease(t *testing.T) {
	app, err := NewServer(DemoSource(), quiet, "", true)
	if err != nil {
		t.Fatal(err)
	}
	n := release.Notice{Version: "v1.0.0", Notes: "https://github.com/x/y/releases"}
	app.Release = func() release.Notice { return n }
	h := app.Routes()
	if b := get(h, "/").Body.String(); !strings.Contains(b, ">v1.0.0</a>") || strings.Contains(b, "is available") {
		t.Error("up to date: wants the version and no notice")
	}
	n.Latest, n.Command = "v1.1.0", "update.sh --version v1.1.0"
	if b := get(h, "/").Body.String(); !strings.Contains(b, "v1.1.0 is available") || !strings.Contains(b, n.Command) {
		t.Error("a newer release isn't shown")
	}
	if b := get(h, "/api/status").Body.String(); !strings.Contains(b, `"latest":"v1.1.0"`) {
		t.Error("the API doesn't name it:", b)
	}
}

const testToken = "0123456789abcdef0123456789abcdef" // gitleaks:allow (test value)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

func doc(now time.Time) string {
	return `{"schema_version":2,"generated_at":` + itoa(now.Unix()) + `,"hostname":"testhost",
	  "raid":{"present":true,"device":"/dev/md0","level":"raid1","state":"clean","status":"clean","protected":true,
	          "members":[{"device":"/dev/sda1","healthy":true,"state":"active sync"}]},
	  "capacity":[{"mount":"/srv/safe","label":"Safe place","mirrored":true,"total_bytes":100,"used_bytes":10,"percent_used":10}]}`
}

func itoa(n int64) string {
	var b [20]byte
	i := len(b)
	for {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
		if n == 0 {
			return string(b[i:])
		}
	}
}

func post(h http.Handler, auth, ctype, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/api/ingest", strings.NewReader(body))
	if auth != "" {
		r.Header.Set("Authorization", auth)
	}
	if ctype != "" {
		r.Header.Set("Content-Type", ctype)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func get(h http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	return w
}

func TestIngest(t *testing.T) {
	st := &status.Store{}
	h := IngestHandler(st, testToken, quiet)
	body := doc(time.Now())

	for name, c := range map[string]struct {
		auth, ctype, body string
		want              int
	}{
		"no token":    {"", "application/json", body, 401},
		"wrong token": {"Bearer " + strings.Repeat("x", 32), "application/json", body, 401},
		"not bearer":  {testToken, "application/json", body, 401},
		"wrong type":  {"Bearer " + testToken, "text/plain", body, 415},
		"bad doc":     {"Bearer " + testToken, "application/json", `{"hostname":"x"}`, 400},
		"too big":     {"Bearer " + testToken, "application/json", `{"errors":["` + strings.Repeat("a", status.MaxBytes) + `"]}`, 413},
	} {
		if w := post(h, c.auth, c.ctype, c.body); w.Code != c.want {
			t.Errorf("%s: %d, want %d", name, w.Code, c.want)
		}
	}
	if st.Get().Doc != nil {
		t.Fatal("a rejected post was stored")
	}
	if w := post(h, "Bearer "+testToken, "application/json", body); w.Code != 204 {
		t.Fatalf("good post: %d %s", w.Code, w.Body)
	}
	if d := st.Get().Doc; d == nil || d.Hostname != "testhost" {
		t.Fatalf("stored = %+v", d)
	}
	if w := get(h, "/api/status"); w.Code != 404 {
		t.Errorf("ingest port serves status: %d", w.Code)
	}
}

func TestDashboardFlow(t *testing.T) {
	st := &status.Store{}
	srv, err := NewServer(StoreSource(st), quiet, "/storage/", false)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Routes()

	// Before the first report: the page says so, health stays 200 (readiness
	// must not wait for data), and the status API is 503.
	if w := get(h, "/storage/"); w.Code != 200 || !strings.Contains(w.Body.String(), "No report from the host collector") {
		t.Errorf("waiting page: %d", w.Code)
	}
	if w := get(h, "/healthz"); w.Code != 200 {
		t.Errorf("healthz before data: %d", w.Code)
	}
	if w := get(h, "/storage/api/status"); w.Code != 503 {
		t.Errorf("status before data: %d", w.Code)
	}

	post(IngestHandler(st, testToken, quiet), "Bearer "+testToken, "application/json", doc(time.Now()))
	w := get(h, "/storage/")
	page := w.Body.String()
	for _, want := range []string{"All systems healthy", "Safe place", "RAID 1 array", "/dev/md0", "testhost", `href="/storage/static/style.css?v=`} {
		if !strings.Contains(page, want) {
			t.Errorf("page lacks %q", want)
		}
	}
	if !strings.Contains(page, "<title>Storage Monitor</title>") {
		t.Error("a healthy page's title should carry no status prefix")
	}
	if strings.Contains(page, "Demo:") {
		t.Error("live page shows the demo banner")
	}
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("CSP = %q", csp)
	}
	if w := get(h, "/storage/api/status"); w.Code != 200 || !strings.Contains(w.Body.String(), `"stale":false`) {
		t.Errorf("status: %d %s", w.Code, w.Body)
	}
	if w := get(h, "/storage/api/ingest"); w.Code != 404 && w.Code != 405 {
		t.Errorf("public port exposes ingest: %d", w.Code)
	}
	if w := post(h, "Bearer "+testToken, "application/json", doc(time.Now())); w.Code == 204 {
		t.Error("public port accepted an ingest")
	}
	if w := get(h, "/"); w.Code != 302 || w.Header().Get("Location") != "/storage/" {
		t.Errorf("root redirect: %d %q", w.Code, w.Header().Get("Location"))
	}
}

func TestStaticCaching(t *testing.T) {
	srv, err := NewServer(DemoSource(), quiet, "/storage", true)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Routes()
	urls := regexp.MustCompile(`(?:href|src)="(/storage/static/[^"]+)"`).FindAllStringSubmatch(get(h, "/storage/").Body.String(), -1)
	if len(urls) != 4 {
		t.Fatalf("%d static files on the page, want 4", len(urls))
	}
	for _, u := range urls {
		if w := get(h, u[1]); w.Code != 200 || !strings.Contains(w.Header().Get("Cache-Control"), "immutable") {
			t.Errorf("%s: %d, Cache-Control %q", u[1], w.Code, w.Header().Get("Cache-Control"))
		}
	}
	// Everything else must be fetched again each time.
	for _, path := range []string{"/storage/", "/storage/api/status", "/storage/static/style.css",
		"/storage/static/style.css?v=other", "/storage/static/gone.css?v=" + srv.assets} {
		if cc := get(h, path).Header().Get("Cache-Control"); strings.Contains(cc, "max-age") {
			t.Errorf("%s: Cache-Control %q", path, cc)
		}
	}
}

func TestDemoScenarios(t *testing.T) {
	srv, err := NewServer(DemoSource(), quiet, "", true)
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Routes()
	for path, want := range map[string]string{
		"/":                     "All systems healthy",
		"/?scenario=rebuilding": "Not protected against drive failure",
		"/?scenario=degraded":   "Array degraded",
		"/?scenario=stale":      "Status data is stale",
		"/?scenario=waiting":    "No report from the host collector",
		"/?scenario=<script>":   "All systems healthy",
	} {
		body := get(h, path).Body.String()
		if !strings.Contains(body, want) || !strings.Contains(body, "Demo:") {
			t.Errorf("%s: lacks %q or the demo banner", path, want)
		}
		if strings.Contains(body, "<script>") {
			t.Errorf("%s: reflected the scenario unescaped", path)
		}
	}
}
