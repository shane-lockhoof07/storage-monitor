// storage-monitor serves a read-only storage dashboard: RAID, SMART, capacity
// and host health, from a document the host collector posts.
//
// It never touches block devices: the collector runs as root on the host and
// POSTs its report to the ingest port.
//
// Environment:
//
//	ADDR          dashboard listen address (default :8080)
//	INGEST_ADDR   ingest listen address (default :8081); keep it off the ingress
//	INGEST_TOKEN  bearer token the collector sends (at least 32 characters)
//	BASE_PATH     path prefix the app is served under, e.g. /storage
//	DEMO          "1" serves made-up data: no collector, ingest off
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"storage-monitor/internal/status"
	"storage-monitor/internal/web"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("exiting", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	demoMode := os.Getenv("DEMO") == "1"
	basePath := os.Getenv("BASE_PATH")

	var servers []*http.Server
	var src web.Source
	if demoMode {
		src = web.DemoSource()
		log.Info("demo mode: made-up data, ingest off")
	} else {
		token := os.Getenv("INGEST_TOKEN")
		if len(token) < 32 {
			return errors.New("INGEST_TOKEN: set it, at least 32 characters (or DEMO=1)")
		}
		store := &status.Store{}
		src = web.StoreSource(store)
		servers = append(servers, newServer(env("INGEST_ADDR", ":8081"), web.IngestHandler(store, token, log)))
	}

	app, err := web.NewServer(src, log, basePath, demoMode)
	if err != nil {
		return err
	}
	servers = append(servers, newServer(env("ADDR", ":8080"), app.Routes()))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errc := make(chan error, len(servers))
	for _, hs := range servers {
		log.Info("listening", "addr", hs.Addr, "base_path", basePath)
		go func() {
			if err := hs.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		}()
	}

	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	// Graceful shutdown so rollouts don't cut off in-flight requests.
	shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, hs := range servers {
		_ = hs.Shutdown(shut)
	}
	return err
}

func newServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      20 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}
}
