// Command app runs the footballers registry as an HTTP service: players are
// created through the API and evaluated asynchronously by a worker pool.
// Stop it with Ctrl+C (SIGINT) or SIGTERM for a graceful shutdown.
package main

import (
	"context"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"footballers/internal/api"
	"footballers/internal/processing"
	"footballers/internal/repository"
	"footballers/internal/server"
	"footballers/internal/service"
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("error: %v", err)
	}
}

func run() error {
	addr := flag.String("addr", ":8080", "HTTP listen address")
	workers := flag.Int("workers", 3, "number of worker goroutines (at least 2)")
	queue := flag.Int("queue", 8, "capacity of the bounded task queue")
	taskTimeout := flag.Duration("task-timeout", 5*time.Second, "timeout for evaluating one player")
	shutdownTimeout := flag.Duration("shutdown-timeout", 10*time.Second, "maximum time to wait for a graceful shutdown")
	flag.Parse()

	// Wiring: the concrete storage is chosen here, and only here.
	svc := service.NewPlayerService(repository.NewMemoryRepository())

	pool, err := processing.NewPool(svc, processing.Config{
		Workers:     *workers,
		QueueSize:   *queue,
		TaskTimeout: *taskTimeout,
	})
	if err != nil {
		return err
	}
	srv, err := server.New(server.Config{
		Addr:            *addr,
		ShutdownTimeout: *shutdownTimeout,
		Logf:            log.Printf,
	}, api.NewHandler(svc, pool), pool)
	if err != nil {
		return err
	}
	if err := pool.Start(); err != nil {
		return err
	}

	// The first SIGINT/SIGTERM cancels ctx, which starts the graceful shutdown.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		// After the first signal restore the default behaviour, so that a second
		// Ctrl+C kills the process at once if the shutdown seems stuck.
		<-ctx.Done()
		stop()
	}()

	log.Printf("listening on %s (workers=%d, queue=%d, task timeout=%s); Ctrl+C to stop",
		*addr, *workers, *queue, *taskTimeout)
	if err := srv.ListenAndServe(ctx); err != nil {
		return err
	}
	log.Println("shutdown complete")
	return nil
}
