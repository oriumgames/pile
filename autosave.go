package pile

import (
	"sync"
	"time"
)

// AutoSave starts a background ticker that schedules a coalesced save every
// interval. The returned stop function halts it; it also stops on Close.
//
// It saves through SaveAsync, so a failed autosave is reported to OnSaveError, or
// by the next Save, which keeps only the most recent failure.
// What it did not write stays pending for the next save, Close's included. If Close
// fails, as when the disk is full, AutoSave repeats it until it works.
//
// An interval of 0 or less turns it off.
func (p *Provider) AutoSave(interval time.Duration) (stop func()) {
	if interval <= 0 {
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				p.mu.Lock()
				closed, again := p.closed, p.closeFailed
				p.mu.Unlock()
				if closed {
					return
				}
				if again {
					_ = p.closeAgain() // it reports what is wrong
					continue
				}
				p.SaveAsync()
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { close(done) }) }
}
