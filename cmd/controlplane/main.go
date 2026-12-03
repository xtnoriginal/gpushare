// Command controlplane runs the GPU marketplace's API, scheduler and metering.
//
//	ENROLL_TOKEN=... RENTER_API_KEY=... go run ./cmd/controlplane -addr :8080 -state state.json
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"gpushare/internal/server"
	"gpushare/internal/store"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	statePath := flag.String("state", "state.json", "snapshot file (empty = memory only)")
	flag.Parse()

	enroll := os.Getenv("ENROLL_TOKEN")
	renterKey := os.Getenv("RENTER_API_KEY")
	if len(enroll) < 16 || len(renterKey) < 16 {
		log.Fatal("set ENROLL_TOKEN and RENTER_API_KEY (at least 16 characters each)")
	}

	st, err := store.Open(*statePath)
	if err != nil {
		log.Fatalf("open state: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Failover and time limits.
	go func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				st.Sweep(now)
			}
		}
	}()

	srv := &http.Server{
		Addr:              *addr,
		Handler:           (&server.Server{Store: st, EnrollToken: enroll, RenterAPIKey: renterKey}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	log.Printf("control plane listening on %s (state: %q)", *addr, *statePath)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
