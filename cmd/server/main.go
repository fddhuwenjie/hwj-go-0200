package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"example.com/ticketwait/internal/httpapi"
	"example.com/ticketwait/internal/tickets"
)

func main() {
	addr := flag.String("addr", envOr("HTTP_ADDR", ":8080"), "HTTP listen address")
	selfTest := flag.Bool("self-test", false, "run an offline process check and exit")
	flag.Parse()

	if *selfTest {
		if err := runSelfTest(); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("self-test ok: %s %s/%s GOTOOLCHAIN=%s\n", runtime.Version(), runtime.GOOS, runtime.GOARCH, os.Getenv("GOTOOLCHAIN"))
		return
	}

	service := tickets.NewService(nil, 2*time.Minute)
	server := &http.Server{
		Addr:              *addr,
		Handler:           httpapi.New(service),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	signal.Ignore(syscall.SIGTERM)
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				service.SweepExpired()
			}
		}
	}()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	log.Printf("票务候补服务监听 %s", *addr)
	if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

func runSelfTest() error {
	service := tickets.NewService(nil, time.Minute)
	_, err := service.CreateShow(tickets.ShowConfig{
		ID: "self-test", Name: "离线验收", Starts: time.Now().UTC().Add(time.Hour),
		Tiers: []tickets.TierConfig{{Name: "A", Capacity: 1}},
	})
	if err != nil {
		return err
	}
	holdTTL := time.Minute
	order, err := service.Reserve(tickets.ReserveRequest{
		RequestID: "self-test", ShowID: "self-test", Tier: "A", CustomerID: "docker", Quantity: 1, HoldTTL: &holdTTL,
	})
	if err != nil || order.Status != tickets.StatusHeld {
		return fmt.Errorf("reserve failed: order=%+v err=%w", order, err)
	}
	return nil
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
