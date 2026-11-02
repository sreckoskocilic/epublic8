package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"epublic8/internal/config"
	"epublic8/internal/handler"
	"epublic8/internal/metrics"
	"epublic8/internal/model"
	"epublic8/internal/tracing"
)

func main() {
	cfg, err := config.LoadFromFlag()
	if err != nil {
		log.Fatalf("failed to load config: %v", err)
	}

	log.Printf("Using configuration:\n%s", cfg.String())

	tracingCleanup, err := tracing.Init(cfg.Tracing)
	if err != nil {
		log.Printf("warning: failed to initialize tracing: %v", err)
	}
	defer func() {
		if err := tracingCleanup(); err != nil {
			log.Printf("warning: tracing cleanup error: %v", err)
		}
	}()

	model.LogToolAvailability(log.Printf)

	processor := model.NewDocumentProcessor(cfg.OCR.Concurrency, cfg.OCR.Languages)

	webHandler, err := handler.NewWebHandler(processor, cfg.EPUB.OutputDir, cfg.Security, cfg.Metrics, cfg.EPUB.ChapterWords)
	if err != nil {
		log.Fatalf("failed to initialize web handler: %v", err)
	}
	defer webHandler.Close()

	cleanupCtx, cleanupCancel := context.WithCancel(context.Background())
	defer cleanupCancel()
	if cfg.Cleanup.Enabled || cfg.EPUB.OutputDir == "" {
		go cleanupLoop(cleanupCtx, webHandler.OutputDir(), cfg.Cleanup.RetentionHours, cfg.Cleanup.IntervalHours)
	}

	httpServer := &http.Server{
		Addr:              net.JoinHostPort(cfg.Server.HTTPHost, cfg.Server.HTTPPort),
		Handler:           metrics.Middleware(cfg.Metrics.Path, http.HandlerFunc(webHandler.ServeHTTP)),
		ReadTimeout:       10 * time.Minute,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      15 * time.Minute,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		log.Printf("HTTP server listening on %s", httpServer.Addr)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("failed to serve http: %v", err)
		}
	}()

	log.Printf("Document Processing Service ready: http://localhost:%s", cfg.Server.HTTPPort)
	log.Printf("  OCR Languages: %v", cfg.OCR.Languages)

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	log.Println("Shutting down, waiting for running conversions (signal again to force)...")
	ctx, cancel := context.WithTimeout(context.Background(), handler.ProcessTimeout+30*time.Second)
	defer cancel()
	go func() {
		<-sigCh
		log.Println("Forced shutdown")
		cancel()
	}()
	if err := httpServer.Shutdown(ctx); err != nil {
		log.Printf("HTTP shutdown error: %v", err)
	}
}

func cleanupLoop(ctx context.Context, dir string, retentionHours, intervalHours int) {
	if retentionHours <= 0 {
		retentionHours = 24
	}
	if intervalHours <= 0 {
		intervalHours = 1
	}
	retention := time.Duration(retentionHours) * time.Hour
	interval := time.Duration(intervalHours) * time.Hour
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			log.Printf("cleanup: failed to read dir %s: %v", dir, err)
			continue
		}
		cutoff := time.Now().Add(-retention)
		for _, e := range entries {
			if e.IsDir() || filepath.Ext(e.Name()) != ".epub" {
				continue
			}
			info, err := e.Info()
			if err != nil {
				log.Printf("cleanup: failed to stat %s: %v", e.Name(), err)
				continue
			}
			if info.ModTime().After(cutoff) {
				continue
			}
			path := filepath.Join(dir, e.Name())
			if err := os.Remove(path); err != nil {
				log.Printf("cleanup: failed to remove %s: %v", e.Name(), err)
			} else {
				log.Printf("cleanup: removed %s", e.Name())
			}
		}
	}
}
