package main

// The nightly ledger snapshot loop (#56): the guildhall snapshots
// itself — VACUUM INTO a timestamped file, then retention prunes —
// on the --backup-interval cadence, in its own file beside the boot
// wiring that starts it. Extracted from main.go to keep that file
// under the length gate; the logic is unchanged.

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func startBackupLoop(
	led *ledger.Store,
	cfg serverCfg,
	log *slog.Logger,
) (context.CancelFunc, <-chan struct{}) {
	if cfg.backupDir == "" {
		return func() {}, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		snapshot := func() {
			path, err := led.Snapshot(ctx, cfg.backupDir)
			if err != nil {
				log.Error(
					"ledger snapshot failed; the previous snapshots stand",
					"err",
					err,
				)
				return
			}
			log.Info("ledger snapshot written", "path", path)
			if err := ledger.PruneSnapshots(cfg.backupDir, cfg.backupKeep); err != nil {
				log.Error(
					"ledger snapshot prune failed",
					"dir",
					cfg.backupDir,
					"keep",
					cfg.backupKeep,
					"err",
					err,
				)
			}
		}
		snapshot()
		ticker := time.NewTicker(cfg.backupInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				snapshot()
			}
		}
	}()
	return cancel, done
}

func ensureBackupDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("backup dir %s: %w", dir, err)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("backup dir %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("backup dir %s is not a directory", dir)
	}
	probe, err := os.CreateTemp(dir, ".backup-probe-*")
	if err != nil {
		return fmt.Errorf("backup dir %s is not writable: %w", dir, err)
	}
	name := probe.Name()
	if err := probe.Close(); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("backup dir %s is not writable: %w", dir, err)
	}
	_ = os.Remove(name)
	return nil
}
