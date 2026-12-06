package config

import (
	"context"
	"log/slog"
	"time"
)

// Watcher периодически проверяет отпечаток конфигурационных файлов и при изменении
// перечитывает конфигурацию. Используется опрос, а не inotify: он одинаково надёжно
// работает с атомарной заменой файлов, symlink-ротацией ConfigMap/Secret в Kubernetes,
// bind-mount в Docker и сетевыми ФС.
type Watcher struct {
	Paths  []string
	Logger *slog.Logger
	// Apply вызывается с новой валидной конфигурацией. Ошибка применения логируется.
	Apply func(*Loaded) error
}

// Run блокируется до отмены контекста.
func (w *Watcher) Run(ctx context.Context, current *Loaded) {
	log := w.Logger
	if log == nil {
		log = slog.Default()
	}
	last := current.Digest
	interval := current.Config.Watch.Interval
	t := time.NewTimer(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		fp := DiskDigest(w.Paths, current)
		if fp != last {
			// Небольшая пауза: даём редактору/оркестратору дописать все файлы.
			select {
			case <-ctx.Done():
				return
			case <-time.After(interval / 4):
			}
			loaded, err := Load(w.Paths)
			if err != nil {
				log.Error("config reload failed, keeping previous configuration", "err", err)
				last = fp // не повторяем ошибку, пока файлы снова не изменятся
			} else {
				if err := w.Apply(loaded); err != nil {
					log.Error("config apply failed", "err", err)
				} else {
					log.Info("configuration reloaded", "sources", loaded.Sources)
				}
				current = loaded
				last = loaded.Digest
				if loaded.Config.Watch.Interval > 0 {
					interval = loaded.Config.Watch.Interval
				}
			}
		}
		t.Reset(interval)
	}
}
