package engine

import (
	"context"
	"io"
	"log/slog"
	"os"
	"time"
)

// WatchConfig polls path every interval and calls apply with the new,
// validated configuration whenever the file's modification time or size
// changes. A file that fails to load or apply is logged and skipped; the
// running configuration stays in place. It returns when ctx is done.
//
// Polling (instead of fsnotify) keeps the module free of dependencies and
// works the same on every OS, network filesystems and Kubernetes
// ConfigMaps, which are updated by symlink swap.
func WatchConfig(ctx context.Context, path string, interval time.Duration, log *slog.Logger, apply func(Config) error) {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	stamp := func() (time.Time, int64, bool) {
		fi, err := os.Stat(path)
		if err != nil {
			return time.Time{}, 0, false
		}
		return fi.ModTime(), fi.Size(), true
	}
	lastMod, lastSize, _ := stamp()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		mod, size, ok := stamp()
		if !ok || (mod.Equal(lastMod) && size == lastSize) {
			continue
		}
		lastMod, lastSize = mod, size
		cfg, err := LoadConfig(path)
		if err != nil {
			log.Warn("config reload rejected", "path", path, "err", err)
			continue
		}
		if err := apply(cfg); err != nil {
			log.Warn("config reload not applied", "path", path, "err", err)
			continue
		}
		log.Info("config reloaded", "path", path, "kpis", len(cfg.KPIs))
	}
}
