// Command piholesync keeps one or more secondary Pi-hole v6 instances in
// sync with a primary instance.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/joshuapack/piholesync/internal/config"
	"github.com/joshuapack/piholesync/internal/pihole"
	"github.com/joshuapack/piholesync/internal/syncer"
)

var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "piholesync:", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", envOr("PIHOLESYNC_CONFIG", "config.yaml"), "path to the YAML config file")
	once := flag.Bool("once", false, "sync once and exit instead of running continuously")
	dryRun := flag.Bool("dry-run", false, "log what would change without changing secondaries")
	debug := flag.Bool("debug", false, "enable debug logging")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		return nil
	}

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}

	opts := pihole.Options{InsecureSkipVerify: cfg.InsecureSkipVerify}
	primary := pihole.New(cfg.Primary.URL, cfg.Primary.Password, opts)
	clients := []*pihole.Client{primary}
	var secondaries []syncer.API
	for _, s := range cfg.Secondaries {
		c := pihole.New(s.URL, s.Password, opts)
		clients = append(clients, c)
		secondaries = append(secondaries, c)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Free the API sessions on exit; Pi-hole only allows a limited number.
	defer func() {
		lctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, c := range clients {
			_ = c.Logout(lctx)
		}
	}()

	s := syncer.New(cfg, primary, secondaries, log, *dryRun)
	log.Info("piholesync starting", "version", version, "primary", primary.BaseURL(),
		"secondaries", len(secondaries), "interval", cfg.Interval, "dry_run", *dryRun)

	if *once {
		return s.RunOnce(ctx)
	}

	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()
	for {
		if err := s.RunOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
			log.Error("sync run had errors; will retry next interval", "err", err)
		}
		select {
		case <-ctx.Done():
			log.Info("shutting down")
			return nil
		case <-ticker.C:
		}
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
