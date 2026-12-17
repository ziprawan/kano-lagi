package platform

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync/atomic"
	"time"

	"github.com/robfig/cron/v3"
)

// Scheduler runs recurring cron jobs pinned to Asia/Jakarta time with
// single-flight overlap skipping, panic recovery, and graceful shutdown.
type Scheduler struct {
	cron    *cron.Cron
	rootCtx context.Context
	log     *slog.Logger
}

// NewScheduler creates a scheduler whose job contexts derive from rootCtx.
func NewScheduler(rootCtx context.Context, log *slog.Logger) *Scheduler {
	c := cron.New(cron.WithLocation(Jakarta()))
	return &Scheduler{
		cron:    c,
		rootCtx: rootCtx,
		log:     log.With("component", "scheduler"),
	}
}

// AddJob registers a cron job using standard 5-field cron syntax (e.g. "0 * * * *").
// If a previous run of the same job is still active, the new tick is skipped.
func (s *Scheduler) AddJob(name, spec string, timeout time.Duration, fn func(context.Context) error) error {
	var running atomic.Bool

	_, err := s.cron.AddFunc(spec, func() {
		if !running.CompareAndSwap(false, true) {
			s.log.Warn("melewati cron job karena eksekusi sebelumnya masih berjalan", "job", name)
			return
		}
		defer running.Store(false)

		defer func() {
			if r := recover(); r != nil {
				s.log.Error("panic pada cron job", "job", name, "panic", r, "stack", string(debug.Stack()))
			}
		}()

		ctx := s.rootCtx
		var cancel context.CancelFunc
		if timeout > 0 {
			ctx, cancel = context.WithTimeout(s.rootCtx, timeout)
			defer cancel()
		}

		start := time.Now()
		if err := fn(ctx); err != nil {
			s.log.Error("cron job gagal", "job", name, "err", err, "duration", time.Since(start))
			return
		}
		s.log.Debug("cron job selesai", "job", name, "duration", time.Since(start))
	})
	if err != nil {
		return fmt.Errorf("daftarkan cron job %q (%q): %w", name, spec, err)
	}
	return nil
}

// Start begins executing registered jobs in the background.
func (s *Scheduler) Start() {
	s.cron.Start()
}

// Stop halts scheduling new ticks and waits for active jobs to finish or ctx to expire.
func (s *Scheduler) Stop(ctx context.Context) {
	done := s.cron.Stop()
	select {
	case <-done.Done():
	case <-ctx.Done():
		s.log.Warn("shutdown scheduler melebihi batas waktu")
	}
}
