package pile

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/df-mc/dragonfly/server/block"
	"github.com/df-mc/dragonfly/server/block/cube"
	"github.com/df-mc/dragonfly/server/world"
)

// killedPositions are where the server of TestKilledServer writes, in chunks far
// from each other. Every place holds a number, as bits that are stone or dirt.
var killedPositions = []cube.Pos{{0, 0, 0}, {40, 100, 8}, {-300, -60, 500}, {2000, 250, -9}}

func readNumber(tx *world.Tx, pos cube.Pos) (n int) {
	for i := range 20 {
		if tx.Block(pos.Add(cube.Pos{0, i, 0})) == (block.Stone{}) {
			n |= 1 << i
		}
	}
	return n
}

func writeNumber(tx *world.Tx, pos cube.Pos, n int) {
	for i := range 20 {
		var b world.Block = block.Dirt{}
		if n>>i&1 != 0 {
			b = block.Stone{}
		}
		tx.SetBlock(pos.Add(cube.Pos{0, i, 0}), b, &world.SetOpts{DisableBlockUpdates: true, DisableLiquidDisplacement: true})
	}
}

// TestKilledServer runs a real server world in another process and kills it at
// random moments. What the server said it saved must be there afterwards.
func TestKilledServer(t *testing.T) {
	if path := os.Getenv("PILE_KILLED_SERVER"); path != "" {
		killedServer(path)
	}
	stone()
	path := filepath.Join(t.TempDir(), "w.pile")
	start, kills, oldest, newest := time.Now(), 0, 0, 0
	for ; kills < 8 || time.Since(start) < *long; kills++ {
		cmd := exec.Command(os.Args[0], "-test.run=^TestKilledServer$")
		cmd.Env = append(os.Environ(), "PILE_KILLED_SERVER="+path)
		cmd.Stderr = os.Stderr
		out := must(cmd.StdoutPipe())
		check(t, cmd.Start())
		lines := bufio.NewScanner(out)
		if !lines.Scan() || lines.Text() != "ready" {
			_ = cmd.Process.Kill()
			t.Fatalf("the server did not start: %q", lines.Text())
		}
		time.AfterFunc(time.Duration(rand.Int64N(int64(250*time.Millisecond))), func() { _ = cmd.Process.Kill() })
		// Of a save that was not finished, some places may have the number.
		saved, tried := oldest, newest
		for lines.Scan() {
			var n int
			if _, err := fmt.Sscanf(lines.Text(), "saved %d", &n); err == nil {
				saved = n
			} else if _, err := fmt.Sscanf(lines.Text(), "try %d", &n); err == nil {
				tried = n
			} else {
				t.Fatalf("the server said %q", lines.Text())
			}
		}
		_ = cmd.Wait()
		// The last line may have been cut off.
		tried++

		if r, err := Verify(path); errors.Is(err, os.ErrNotExist) && saved == 0 {
			continue
		} else if err != nil || len(r.Problems) > 0 {
			t.Fatalf("after %d kills: %v %+v", kills+1, err, r)
		}
		oldest, newest = 1<<30, 0
		p := open(t, path, ReadOnly())
		w := world.Config{Provider: p, Synchronous: true, ReadOnly: true}.New()
		w.Do(func(tx *world.Tx) {
			for _, pos := range killedPositions {
				n := readNumber(tx, pos)
				if n < saved || n > tried {
					t.Errorf("after %d kills: %v has %d, saved was %d and tried %d", kills+1, pos, n, saved, tried)
				}
				oldest, newest = min(oldest, n), max(newest, n)
			}
		})
		check(t, w.Close())
		if t.Failed() {
			return
		}
	}
	t.Logf("%d kills, %d saves", kills, newest)
}

func killedServer(path string) {
	fail := func(err error) {
		if err != nil {
			fmt.Println("error:", err)
			os.Exit(1)
		}
	}
	p, err := Open(path, KeepSnapshots(300*time.Millisecond, 3), OnSaveError(func(err error) { fail(err) }))
	fail(err)
	defer p.AutoSave(7 * time.Millisecond)()
	w := world.Config{Provider: p}.New()
	n := 0
	fail(w.Do(func(tx *world.Tx) {
		for _, pos := range killedPositions {
			n = max(n, readNumber(tx, pos))
		}
	}).Wait(context.Background()))
	fmt.Println("ready")
	for n++; ; n++ {
		fmt.Println("try", n)
		fail(w.Do(func(tx *world.Tx) {
			for _, pos := range killedPositions {
				writeNumber(tx, pos, n)
			}
		}).Wait(context.Background()))
		w.Save()
		fail(p.Save())
		fmt.Println("saved", n)
	}
}
