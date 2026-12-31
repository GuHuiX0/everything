package engine

import (
	"context"
	"errors"
	"time"

	"github.com/GuHuiX0/everything/internal/store"
)

// keepSaved writes changes to the snapshot at regular intervals and after scans.
func (e *Engine) keepSaved(ctx context.Context) {
	t := time.NewTicker(time.Duration(e.cfg.SaveInterval))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			e.save(false)
		case <-e.saveNow:
			e.save(true)
		}
	}
}

// save writes what has changed since the last time. It is called by one
// goroutine at a time. mark is set if the time should be written as well, even
// if that is all there is.
//
// It cannot be cancelled: what is not saved now would have to be saved by Close,
// while the user is waiting.
func (e *Engine) save(mark bool) {
	ctx := context.Background()
	begin := time.Now()
	if e.index.NeedsCompact() {
		e.index.Compact()
	}
	when := e.current()
	n, err := e.store.Save(ctx, e.index)
	if errors.Is(err, store.ErrDamaged) {
		e.log.Warn("snapshot is damaged, writing a new one", "error", err)
		e.index.Compact() // makes Save write everything
		if err = e.store.Recreate(); err == nil {
			n, err = e.store.Save(ctx, e.index)
		}
	}
	if err == nil && !when.IsZero() && (n > 0 || mark) {
		err = e.store.SetLastScan(when, settings(e.cfg))
	}
	if n > 0 {
		e.log.Debug("saved", "entries", n, "took", time.Since(begin))
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if err == nil {
		e.saved = begin
	} else if e.saveErr == nil { // say it once, not every 30 seconds
		e.log.Error("cannot save the index, trying again later", "error", err)
	}
	e.saveErr = err
}
