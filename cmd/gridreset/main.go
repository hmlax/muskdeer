// Command gridreset releases long grids stuck STOPPING on a stop-loss whose
// outcome the connected venue can never report, against an explicit approval.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hmlax/muskdeer/deer"
	"github.com/hmlax/muskdeer/deer/migrate"
	venuemigrate "github.com/hmlax/muskdeer/deer/migrate/venue"
	"github.com/hmlax/muskdeer/deer/postgres"
	"github.com/hmlax/muskdeer/deer/trading/domain"
	"github.com/hmlax/muskdeer/deer/trading/native"
	himalaya "github.com/hmlax/muskdeer/execution/adapters/himalaya"
	venueexecution "github.com/hmlax/muskdeer/execution/venue"
)

const (
	messageManifestRequired = "gridreset requires -manifest"
	messageResetFailed      = "legacy grid reset failed: "
	reasonDependency        = "dependency or approval failure"
	reasonMismatch          = "stored grid does not match the approval"
	reasonVenue             = "venue is not flat or still knows the stop"
	messageResult           = "instance=%d key=%s state=STOPPED lots=0 desired_running=%t control_version=%d applied=%t\n"
	messagePreview          = "instance=%d key=%s matches approval desired_running=%t control_version=%d applied=false\n"
	maximumManifestBytes    = 64 * 1024
	maximumResets           = 8
	venuePause              = 2 * time.Second
	venueTimeout            = 5 * time.Second
)

// stageError names the step that failed; raw error text is never printed
// because dependency errors can carry addresses or configuration.
type stageError struct {
	stage string
	err   error
}

func (e *stageError) Error() string { return e.stage + ": " + e.err.Error() }
func (e *stageError) Unwrap() error { return e.err }

func at(stage string, err error) error {
	if err == nil {
		return nil
	}
	return &stageError{stage: stage, err: err}
}

// errorClass reports only fixed sentinel names.
func errorClass(err error) string {
	for _, known := range []struct {
		name string
		err  error
	}{
		{"legacy_grid_mismatch", venueexecution.ErrLegacyGridMismatch},
		{"legacy_grid_venue", venueexecution.ErrLegacyGridVenue},
		{"invalid_config", venueexecution.ErrInvalidConfig},
		{"invalid_snapshot", venueexecution.ErrInvalidSnapshot},
		{"outcome_unknown", domain.ErrOutcomeUnknown},
		{"invalid", native.ErrInvalid},
		{"deadline", context.DeadlineExceeded},
		{"canceled", context.Canceled},
		{"not_found", fs.ErrNotExist},
		{"permission", fs.ErrPermission},
	} {
		if errors.Is(err, known.err) {
			return known.name
		}
	}
	return "other"
}

type manifest struct {
	Resets []venueexecution.LegacyGridReset `json:"resets"`
}

func main() { os.Exit(command()) }

func command() int {
	path := flag.String("manifest", "", "reviewed legacy grid reset approval")
	apply := flag.Bool("apply", false, "apply the approval; default checks only")
	flag.Parse()
	if *path == "" || flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, messageManifestRequired)
		return 2
	}
	signals, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(signals, 2*time.Minute)
	defer cancel()
	if err := run(ctx, *path, *apply); err != nil {
		reason := reasonDependency
		if errors.Is(err, venueexecution.ErrLegacyGridMismatch) {
			reason = reasonMismatch
		}
		if errors.Is(err, venueexecution.ErrLegacyGridVenue) {
			reason = reasonVenue
		}
		stage := "unknown"
		var failed *stageError
		if errors.As(err, &failed) {
			stage = failed.stage
		}
		fmt.Fprintln(os.Stderr, messageResetFailed+reason+" stage="+stage+" class="+errorClass(err)+" upstream_code="+native.UpstreamCodes(err))
		return 1
	}
	return 0
}

func load(path string) (*manifest, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(file, maximumManifestBytes+1))
	if err = errors.Join(err, file.Close()); err != nil {
		return nil, err
	}
	if len(raw) > maximumManifestBytes {
		return nil, native.ErrInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	approved := &manifest{}
	if err := decoder.Decode(approved); err != nil || decoder.More() {
		return nil, errors.Join(native.ErrInvalid, err)
	}
	if len(approved.Resets) == 0 || len(approved.Resets) > maximumResets {
		return nil, native.ErrInvalid
	}
	seen := make(map[int64]bool, len(approved.Resets))
	for _, reset := range approved.Resets {
		if seen[reset.InstanceID] {
			return nil, native.ErrInvalid
		}
		seen[reset.InstanceID] = true
	}
	return approved, nil
}

func run(ctx context.Context, path string, apply bool) (result error) {
	approved, err := load(path)
	if err != nil {
		return at("manifest", err)
	}
	cfg, err := deer.LoadNacosConfig(ctx, "execution")
	if err != nil || cfg.GetName() != "execution" {
		return at("config", errors.Join(native.ErrInvalid, err))
	}
	db, err := postgres.New(ctx, cfg.Postgres, "legacy-grid-reset")
	if err != nil {
		return at("database", err)
	}
	defer func() { result = errors.Join(result, db.Close()) }()
	if err := migrate.CheckCurrent(ctx, db.GORM()); err != nil {
		return at("schema", err)
	}
	if err := venuemigrate.Check(ctx, db.GORM()); err != nil {
		return at("venue_schema", err)
	}
	// Like the running execution service, a configured venue connection takes
	// its business settings from the service configuration, not the legacy
	// shared startup policy (per-instance timings may now differ).
	if cfg.GetVenueConnection() == nil || cfg.GetBusiness().GetExecutionVenue() != native.Venue {
		return at("policy", native.ErrInvalid)
	}
	client, err := himalaya.NewClient(ctx, venueexecution.Config{
		Target:  cfg.GetVenueConnection().GetTarget(),
		Token:   os.Getenv(cfg.GetVenueConnection().GetTokenEnv()),
		Timeout: venueTimeout,
	}, nil)
	if err != nil {
		return at("venue_connect", err)
	}
	defer func() { result = errors.Join(result, client.Close(context.WithoutCancel(ctx))) }()
	// Every approval is checked against the stored grid and the venue before
	// any is applied; the apply re-checks the stored grid under its locks.
	for _, reset := range approved.Resets {
		preview, err := venueexecution.ResetLegacyGrid(ctx, db.GORM(), reset, false)
		if err != nil {
			return at("grid_check", err)
		}
		if err := venueexecution.VerifyLegacyGridVenue(ctx, client, reset, venuePause); err != nil {
			return at("venue_check", err)
		}
		fmt.Printf(messagePreview, reset.InstanceID, reset.InstanceKey, preview.DesiredRunning, preview.ControlVersion)
	}
	if !apply {
		return nil
	}
	for _, reset := range approved.Resets {
		applied, err := venueexecution.ResetLegacyGrid(ctx, db.GORM(), reset, true)
		if err != nil {
			return at("apply", err)
		}
		fmt.Printf(messageResult, reset.InstanceID, reset.InstanceKey, applied.DesiredRunning, applied.ControlVersion, applied.Applied)
	}
	return nil
}
