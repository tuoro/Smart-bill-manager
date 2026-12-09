package main

import (
	"context"
	"io"
	"log/slog"
	"testing"

	postgresqladapter "github.com/tuoro/smart-bill-manager/apps/api/internal/adapters/postgresql"
)

func TestRunWithSetupModeDoesNotEnterApplication(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	setupCalled := false
	applicationCalled := false
	err := runWith(
		ctx,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		func() (config, error) { return config{}, postgresqladapter.ErrConnectionSettingsAbsent },
		func(context.Context, *slog.Logger) error {
			setupCalled = true
			cancel()
			return nil
		},
		func(context.Context, config, *slog.Logger) error {
			applicationCalled = true
			return nil
		},
	)
	if err != nil || !setupCalled || applicationCalled {
		t.Fatalf("setupCalled=%v applicationCalled=%v error=%v", setupCalled, applicationCalled, err)
	}
}

func TestRunWithConfiguredDatabaseEntersApplication(t *testing.T) {
	setupCalled := false
	applicationCalled := false
	err := runWith(
		context.Background(),
		slog.New(slog.NewTextHandler(io.Discard, nil)),
		func() (config, error) { return config{}, nil },
		func(context.Context, *slog.Logger) error {
			setupCalled = true
			return nil
		},
		func(context.Context, config, *slog.Logger) error {
			applicationCalled = true
			return nil
		},
	)
	if err != nil || setupCalled || !applicationCalled {
		t.Fatalf("setupCalled=%v applicationCalled=%v error=%v", setupCalled, applicationCalled, err)
	}
}
