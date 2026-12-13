package main

import (
	"context"
	"errors"
	"mynews/internal/app/news"
	"mynews/internal/pkg/config"
	"mynews/internal/pkg/logger"
	"mynews/internal/pkg/metrics"
	"os"
	"os/signal"
	"syscall"
)

// healthStaleCycles is how many missed parse cycles mark the loop unhealthy.
const healthStaleCycles = 3

func main() {
	log := logger.New(logger.Info)

	cfg, err := config.New(log)
	if err != nil {
		if errors.Is(err, config.ErrCreatedNewFile) || errors.Is(err, config.ErrValidated) {
			return
		}

		log.Fatal("initiating config failed", err)
	}

	err = cfg.PrepareStorage(log)
	if err != nil {
		log.Fatal("preparing storage failed", err)
	}

	met := metrics.New(cfg.SleepDurationBetweenFeedParsing * healthStaleCycles)

	newsRunner, err := news.New(cfg, met, log)
	if err != nil {
		log.Fatal("initializing news runner failed", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)

	if cfg.MetricsAddr != "" {
		go func() {
			serveErr := met.Serve(ctx, cfg.MetricsAddr)
			if serveErr != nil {
				log.WarnErr("metrics server stopped", serveErr)
			}
		}()

		log.Info("Serving health and metrics on " + cfg.MetricsAddr)
	}

	runErr := newsRunner.Run(ctx, log)

	stop() // restore default signal handling while we shut down

	closeErr := newsRunner.Close()
	if closeErr != nil {
		log.Fatal("failed to checkpoint or close news runner", closeErr)
	}

	if runErr != nil {
		log.Fatal("failed running feed", runErr)
	}
}
