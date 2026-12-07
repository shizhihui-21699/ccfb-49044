// Command pharmacy runs the trial randomization & drug-dispensing service.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"trialpharmacy/internal/domain"
	"trialpharmacy/internal/httpapi"
	"trialpharmacy/internal/service"
	"trialpharmacy/internal/storage"
)

func main() {
	var (
		dbPath    = flag.String("db", "pharmacy.db", "SQLite database file path")
		addr      = flag.String("addr", ":8080", "HTTP listen address")
		config    = flag.String("config", "", "path to study-config JSON to bootstrap (optional)")
		studyCode = flag.String("study", "STUDY-001", "study code this instance serves")
	)
	flag.Parse()

	store, err := storage.Open(*dbPath)
	if err != nil {
		log.Fatalf("open database: %v", err)
	}
	defer store.Close()

	svc := service.New(store, *studyCode, time.Now)

	if *config != "" {
		st, err := loadConfig(*config)
		if err != nil {
			log.Fatalf("load study config: %v", err)
		}
		if err := svc.ConfigureStudy(context.Background(), st, "bootstrap"); err != nil {
			log.Fatalf("configure study: %v", err)
		}
		log.Printf("study %q configured from %s", st.Code, *config)
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           httpapi.New(svc),
		ReadHeaderTimeout: 10 * time.Second,
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	go func() {
		log.Printf("trial pharmacy service listening on %s (study %s, db %s)", *addr, *studyCode, *dbPath)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http server: %v", err)
		}
	}()

	<-stop
	log.Printf("shutting down…")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		log.Printf("graceful shutdown: %v", err)
	}
}

func loadConfig(path string) (*domain.Study, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var st domain.Study
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return &st, nil
}
