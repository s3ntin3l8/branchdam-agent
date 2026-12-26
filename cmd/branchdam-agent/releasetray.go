package main

import (
	"context"

	"github.com/s3ntin3l8/branchdam-agent/internal/queue"
	"github.com/s3ntin3l8/branchdam-agent/internal/release"
)

// trayReleaser is tray.Releaser over internal/release. The config is read at
// each call, so a settings reload applies to the next release.
type trayReleaser struct {
	settings *configSettings
	// store is the tray's open queue.db, or nil: then it is opened per call.
	store *queue.Store
}

func (t *trayReleaser) options() (release.Options, func(), error) {
	cfg := t.settings.currentConfig()
	store, done := t.store, func() {}
	if store == nil {
		var err error
		if store, err = releaseStore(cfg); err != nil {
			return release.Options{}, nil, err
		}
		if store != nil {
			done = func() { _ = store.Close() }
		}
	}
	opts, err := releaseOptions(cfg, store, xmpStatePath())
	if err != nil {
		done()
		return release.Options{}, nil, err
	}
	return opts, done, nil
}

func (t *trayReleaser) Plan(ctx context.Context, paths []string) (*release.Report, error) {
	opts, done, err := t.options()
	if err != nil {
		return nil, err
	}
	defer done()
	return release.Plan(ctx, opts, paths)
}

func (t *trayReleaser) Apply(ctx context.Context, plan *release.Report) (*release.Report, error) {
	opts, done, err := t.options()
	if err != nil {
		return nil, err
	}
	defer done()
	return release.Apply(ctx, opts, plan)
}
