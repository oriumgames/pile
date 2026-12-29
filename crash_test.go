package pile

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

	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/crash"
	"github.com/oriumgames/pile/internal/staging"
)

var long = flag.Duration("long", 0, "how long to run tests with random cases, with new ones every time")

// TestPowerLoss does random things to a world on a simulated disk, on which
// operations fail and the power goes out. What is left must always be the world
// as it was at the last save that succeeded, or at a later one that was tried.
func TestPowerLoss(t *testing.T) {
	stone()
	first, start, n := uint64(0), time.Now(), uint64(0)
	if *long > 0 {
		first = rand.Uint64()
	}
	for ; n < 60 || time.Since(start) < *long; n++ {
		if err := worldPowerLoss(t.TempDir(), first+n); err != nil {
			t.Fatalf("seed %d: %v", first+n, err)
		}
	}
	t.Logf("%d worlds", n)
}

func worldPowerLoss(dir string, seed uint64) (failure error) {
	r := rand.New(rand.NewPCG(seed, 2))
	defer func(n int64) { smallFile = n }(smallFile)
	smallFile = r.Int64N(100_000) // so that saves are added to the file early
	path := filepath.Join(dir, "maps", "w.pile")
	reg := format.NewRegistry(world.DefaultBlockRegistry)
	clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	allowed := []uint64{0} // hashes of what may be left; 0 is no file
	hash := func(p *Provider) uint64 { return must(p.Hash()) }
	saved := func(h uint64) {
		allowed = []uint64{h}
		if _, err := os.Lstat(path); err != nil {
			allowed = []uint64{0} // nothing was ever changed, so there is no file
		}
	}
	left := func(files map[string][]byte) error {
		b, ok := files[path]
		if !ok {
			if allowed[0] != 0 {
				return errors.New("the world is gone")
			}
			return nil
		}
		p, err := OpenBytes(b)
		if err != nil {
			return err
		}
		h, err := p.Hash()
		if err != nil {
			return err
		}
		if !slices.Contains(allowed, h) {
			return errors.New("the world has a state that was never saved, or an old one")
		}
		return nil
	}
	for range 3 { // times the power goes out
		disk, err := crash.Watch(dir)
		if err != nil {
			return err
		}
		stop, off, failing := r.IntN(200), false, false
		var history []string
		disk.Before = func(n int, op staging.Op) error {
			if off {
				return errors.New("the power is out")
			}
			history = append(history, fmt.Sprintf("%d %s to %s %d+%d", op.Kind, strings.TrimPrefix(op.Path, dir), strings.TrimPrefix(op.To, dir), op.Off, len(op.Data)))
			if err := left(disk.After(r)); err != nil && failure == nil {
				failure = fmt.Errorf("%w, after\n%s", err, strings.Join(history[max(0, len(history)-60):], "\n"))
			}
			if off = n >= stop; off {
				return errors.New("the power is out")
			}
			if failing = failing && r.IntN(3) > 0 || r.IntN(40) == 0; failing {
				history[len(history)-1] += " failed"
				return crash.ErrFailed
			}
			return nil
		}
		note := func(f string, args ...any) { history = append(history, "-- "+fmt.Sprintf(f, args...)) }
		opts := []Option{ManualSave(), KeepSnapshots(time.Minute, 2), func(c *config) { c.now = func() time.Time { return clock } }}
		var p *Provider
		for steps := 0; !off && failure == nil && steps < 200; steps++ {
			if p == nil {
				if p, err = Open(path, opts...); err != nil {
					disk.Stop()
					return fmt.Errorf("open after the power was back: %w", err)
				}
			}
			pos := world.ChunkPos{r.Int32N(6), r.Int32N(6)}
			switch k := r.IntN(20); {
			case k < 8:
				e := format.NewEditor(pos[0], pos[1], -4, 24, reg)
				e.SetBlock(uint8(r.IntN(16)), r.IntN(300)-60, uint8(r.IntN(16)), 0, must(reg.ByRuntimeID(uint32(r.IntN(5000)))))
				e.Edited().UserData = make([]byte, r.IntN(4000))
				for i := range e.Edited().UserData {
					e.Edited().UserData[i] = byte(r.Uint32())
				}
				err = p.In([]world.Dimension{world.Overworld, world.Nether}[r.IntN(2)]).StoreChunk(must(e.Chunk()))
			case k < 9:
				err = p.In(world.Overworld).DeleteChunk(pos[0], pos[1])
			case k < 10:
				err = SetMarkers(p, "m", []int{r.Int()})
			case k < 11:
				p.SetUserData([]byte{byte(r.Uint32())})
			case k < 16: // save
				clock = clock.Add(20 * time.Second)
				h := hash(p)
				allowed = append(allowed, h)
				note("save")
				if p.Save() == nil {
					saved(h)
				}
			case k < 17: // close and open
				h := hash(p)
				allowed = append(allowed, h)
				note("close")
				if p.Close() == nil {
					saved(h)
					p = nil
				}
			case k < 19: // go back
				names := must(p.Snapshots())
				if len(names) == 0 {
					continue
				}
				name := names[r.IntN(len(names))]
				q, openErr := Open(must(SnapshotPath(path, name)), ReadOnly())
				if openErr != nil {
					failure = fmt.Errorf("snapshot %s: %w", name, openErr)
					continue
				}
				h := hash(q)
				_ = q.Close()
				allowed = append(allowed, h)
				note("rollback")
				if err := p.Rollback(name); err == nil {
					allowed = []uint64{h}
				} else if errors.Is(err, ErrClosed) {
					p = nil
				}
			default: // move, as the command does
				h := hash(p)
				allowed = append(allowed, h)
				note("close and move")
				if p.Close() != nil {
					continue
				}
				saved(h)
				p = nil
				// What comes out is known only at the end, so try it on a copy.
				moved, moveErr := movedHash(disk, path)
				if errors.Is(moveErr, fs.ErrNotExist) {
					continue
				} else if moveErr != nil {
					failure = moveErr
					continue
				}
				allowed = append(allowed, moved)
				if _, err := MoveWorld(path, MoveOptions{Offset: cube.Pos{16, 0, 0}, KeepUserData: true}); err == nil {
					allowed = []uint64{moved}
				}
			}
			if err != nil && !off {
				disk.Stop()
				return err
			}
			err = nil
		}
		files := disk.After(r)
		disk.Stop()
		if p != nil {
			p.Discard()
		}
		if failure == nil {
			failure = left(files)
		}
		if failure != nil {
			return failure
		}
		if err := crash.Restore(dir, files); err != nil {
			return err
		}
	}
	return os.RemoveAll(dir)
}

// movedHash returns what MoveWorld makes of a world, without touching it.
func movedHash(disk *crash.Disk, path string) (uint64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	resume := disk.Pause()
	defer resume()
	dir, err := os.MkdirTemp("", "pile-moved")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	to := filepath.Join(dir, "w.pile")
	if err := os.WriteFile(to, b, 0o644); err != nil {
		return 0, err
	}
	if _, err := MoveWorld(to, MoveOptions{Offset: cube.Pos{16, 0, 0}, KeepUserData: true}); err != nil {
		return 0, err
	}
	p, err := Open(to, ReadOnly())
	if err != nil {
		return 0, err
	}
	defer p.Close()
	return p.Hash()
}
