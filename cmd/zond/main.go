package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/zond-app/zond/internal/app"
	"github.com/zond-app/zond/internal/buildinfo"
	"github.com/zond-app/zond/internal/config"
	"github.com/zond-app/zond/internal/desktop"
	"github.com/zond-app/zond/internal/secrets"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Getenv, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, getenv func(string) string, stdout io.Writer) error {
	if hasVersionFlag(args) {
		_, err := fmt.Fprintln(stdout, buildinfo.Current().String())
		return err
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	paths, settings, err := config.Load(getenv)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	logger, logCloser, err := config.NewLogger(paths.LogDir, settings.LogLevel)
	if err != nil {
		return fmt.Errorf("init logger: %w", err)
	}
	defer func() { _ = logCloser.Close() }()

	logger.Info("starting zond", buildinfo.Current().LogArgs()...)

	svc, err := app.NewService(
		paths,
		settings,
		app.WithLogger(logger),
		app.WithSecretStore(secrets.NewKeyringStore()),
	)
	if err != nil {
		return fmt.Errorf("init app service: %w", err)
	}
	defer svc.Shutdown()

	return desktop.Run(ctx, svc, logger)
}

func hasVersionFlag(args []string) bool {
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		if arg == "--version" || arg == "-version" || arg == "-v" {
			return true
		}
	}
	return false
}
