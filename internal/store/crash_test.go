package store

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/crash"
	"github.com/oriumgames/pile/internal/staging"
)

var long = flag.Duration("long", 0, "how long to look for crashes that lose a save, with new random cases every time")

// TestPowerLoss saves on a simulated disk where writes fail and the power goes
// out. After every step it looks at what may be left on the disk: that must be
// the last save that was reported as finished, or a complete newer one.
func TestPowerLoss(t *testing.T) {
	seeds, start := uint64(0), time.Now()
	first := uint64(0)
	if *long > 0 {
		first = rand.Uint64()
	}
	for ; seeds < 120 || time.Since(start) < *long; seeds++ {
		if err := powerLoss(t.TempDir(), first+seeds); err != nil {
			t.Fatalf("seed %d: %v", first+seeds, err)
		}
	}
	t.Logf("%d worlds", seeds)
}

var errOff = errors.New("the power is out")

func powerLoss(dir string, seed uint64) error {
	r := rand.New(rand.NewPCG(seed, 1))
	path := filepath.Join(dir, "maps", "w.pile")
	var allowed []string // what the file may hold; "" is no file
	allowed = append(allowed, "")
	saves := 0
	for range 4 { // times the power goes out
		disk, err := crash.Watch(dir)
		if err != nil {
			return err
		}
		end := r.IntN(120)
		var wrong error
		off, failing := false, false
		var history []string
		disk.Before = func(n int, op staging.Op) error {
			if off {
				return errOff
			}
			history = append(history, fmt.Sprintf("%d %s %d+%d", op.Kind, strings.TrimPrefix(op.Path, dir), op.Off, len(op.Data)))
			for range 4 {
				left := disk.After(r)
				got, err := holds(left[path], left[path] != nil)
				if err == nil && !slices.Contains(allowed, got) {
					err = fmt.Errorf("the file holds %.60q", got)
				}
				if err != nil && wrong == nil {
					wrong = fmt.Errorf("%w, allowed is %.300q, after\n%s", err, allowed, strings.Join(history, "\n"))
				}
			}
			if n >= end {
				off = true
				return errOff
			}
			if failing = failing && r.IntN(3) > 0 || r.IntN(25) == 0; failing {
				history[len(history)-1] += " failed"
				return crash.ErrFailed
			}
			return nil
		}
		f, err := Open(path, format.Limits{})
		if errors.Is(err, fs.ErrNotExist) {
			f, err = nil, nil
		}
		if err != nil {
			disk.Stop()
			return fmt.Errorf("open after the power was back: %w", err)
		}
		for !off && wrong == nil {
			saves++
			world, group := fmt.Sprintf("world %d", saves), fmt.Sprintf("group %d %s", saves, strings.Repeat("x", r.IntN(1500)))
			want := world
			if f != nil {
				old, err := content(f)
				if err != nil {
					disk.Stop()
					return fmt.Errorf("the open file: %w", err)
				}
				if _, groups, ok := strings.Cut(old, "|"); ok {
					want += "|" + groups
				}
			}
			allowed = append(allowed, want+"|"+group)
			var w *Writer
			switch {
			case f == nil:
				w, err = Create(path, World)
			case r.IntN(4) == 0 || !f.CanAppend():
				w, err = f.Replace()
			default:
				w, err = f.Append()
			}
			if err != nil {
				if w != nil {
					w.Abort()
				}
				continue
			}
			next, err := trySave(w, f, world, group)
			if next != nil {
				f = next
			}
			if err == nil {
				allowed = allowed[len(allowed)-1:]
			}
			if r.IntN(12) == 0 && f != nil && !off {
				// The program is killed and starts again, but the power stays on.
				_ = f.Close()
				if err := disk.Evict(path, r); err != nil {
					disk.Stop()
					return err
				}
				if f, err = Open(path, format.Limits{}); err != nil {
					disk.Stop()
					return fmt.Errorf("open after the program was killed: %w, after\n%s", err, strings.Join(history, "\n"))
				}
			}
		}
		left := disk.After(r)
		disk.Stop()
		if f != nil {
			_ = f.Close()
		}
		if wrong != nil {
			return wrong
		}
		if err := crash.Restore(dir, left); err != nil {
			return err
		}
	}
	return os.RemoveAll(dir)
}

// holds returns what a file with the given bytes holds.
func holds(b []byte, exists bool) (string, error) {
	if !exists {
		return "", nil
	}
	f, err := OpenBytes(b, format.Limits{})
	if err != nil {
		return "", err
	}
	return content(f)
}
