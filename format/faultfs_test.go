package format

import (
	"errors"
	"fmt"
	"os"
	"slices"
)

// Injectable filesystem faults for the durability suite (§5.6):
//   - crashFile lets a prefix of a chosen write reach disk, then refuses all further
//     writes, syncs and truncates, as a process dying mid-write does.
//   - recordFile's trace plus replayImage models losing any subset of the writes
//     since the last fsync, which a prefix model cannot express.

var errCrash = errors.New("faultfs: simulated crash")

// fsOp is one mutating operation. Reads are not recorded, so operation indices do
// not depend on how a decoder reads.
type fsOp struct {
	kind string // "write", "writeat", "sync", "truncate"
	off  int64
	data []byte // the bytes offered (writes only)
}

func (o fsOp) n() int { return len(o.data) }

func (o fsOp) String() string {
	switch o.kind {
	case "write", "writeat":
		return fmt.Sprintf("%s off=%d len=%d", o.kind, o.off, len(o.data))
	default:
		return o.kind
	}
}

// crashFile wraps a real file and stops it dead at a chosen operation.
//
// When the operation counter reaches crashAt, `partial` bytes land and everything
// after is refused. With transient set only that one operation fails.
type crashFile struct {
	f         *os.File
	crashAt   int // -1 to record without crashing
	partial   int
	transient bool
	// failSyncs refuses every fsync while leaving writes alone: the disk that
	// takes the bytes but will not promise they are durable.
	failSyncs bool

	n    int
	dead bool
	ops  []fsOp
}

func newCrashFile(f *os.File, crashAt, partial int) *crashFile {
	return &crashFile{f: f, crashAt: crashAt, partial: partial}
}

func newTransientFile(f *os.File, failAt, partial int) *crashFile {
	return &crashFile{f: f, crashAt: failAt, partial: partial, transient: true}
}

// recordFile is a crashFile that never crashes: it captures the trace.
func recordFile(f *os.File) *crashFile { return newCrashFile(f, -1, 0) }

// step advances the operation counter and reports how many bytes of the
// operation are allowed through and whether this is where the process dies.
func (c *crashFile) step(op fsOp) (allow int, crash bool) {
	if c.dead {
		return 0, true
	}
	i := c.n
	c.n++
	c.ops = append(c.ops, op)
	if i != c.crashAt {
		return op.n(), false
	}
	c.dead = !c.transient
	if c.partial > op.n() {
		return op.n(), true
	}
	return c.partial, true
}

func (c *crashFile) Write(p []byte) (int, error) {
	off, _ := c.f.Seek(0, 1)
	allow, crash := c.step(fsOp{kind: "write", off: off, data: slices.Clone(p)})
	var n int
	var err error
	if allow > 0 {
		n, err = c.f.Write(p[:allow])
	}
	if crash && err == nil {
		err = errCrash
	}
	return n, err
}

func (c *crashFile) WriteAt(p []byte, off int64) (int, error) {
	allow, crash := c.step(fsOp{kind: "writeat", off: off, data: slices.Clone(p)})
	var n int
	var err error
	if allow > 0 {
		n, err = c.f.WriteAt(p[:allow], off)
	}
	if crash && err == nil {
		err = errCrash
	}
	return n, err
}

func (c *crashFile) Sync() error {
	_, crash := c.step(fsOp{kind: "sync"})
	if crash || c.failSyncs {
		return errCrash
	}
	return c.f.Sync()
}

func (c *crashFile) Truncate(size int64) error {
	if _, crash := c.step(fsOp{kind: "truncate", off: size}); crash {
		return errCrash
	}
	return c.f.Truncate(size)
}

// ReadAt and Stat are not faulted: the model is about what reaches disk.
func (c *crashFile) ReadAt(p []byte, off int64) (int, error) { return c.f.ReadAt(p, off) }
func (c *crashFile) Stat() (os.FileInfo, error)              { return c.f.Stat() }

// Close always closes the real handle, dead or not: the test has to be able to
// reopen the file the crash left behind.
func (c *crashFile) Close() error { return c.f.Close() }

// writeOps returns the indices of the recorded operations that offered bytes.
func (c *crashFile) writeOps() []int {
	var out []int
	for i, op := range c.ops {
		if op.n() > 0 {
			out = append(out, i)
		}
	}
	return out
}

// replayImage builds the image left when only the writes in keep reached disk. A
// later write past a dropped one extends the file with zeros, as on a filesystem.
func replayImage(base []byte, ops []fsOp, keep func(i int) bool) []byte {
	img := slices.Clone(base)
	for i, op := range ops {
		switch op.kind {
		case "write", "writeat":
			if !keep(i) {
				continue
			}
			end := int(op.off) + len(op.data)
			for len(img) < end {
				img = append(img, 0)
			}
			copy(img[op.off:], op.data)
		case "truncate":
			if !keep(i) {
				continue
			}
			if int(op.off) < len(img) {
				img = img[:op.off]
			}
		}
	}
	return img
}

// syncGroups splits a trace into the writes in flight between successful fsyncs; a
// crash may lose any subset of one group and nothing earlier.
func syncGroups(ops []fsOp) [][]int {
	var groups [][]int
	cur := []int{}
	for i, op := range ops {
		switch op.kind {
		case "write", "writeat":
			cur = append(cur, i)
		case "sync":
			groups = append(groups, cur)
			cur = []int{}
		}
	}
	groups = append(groups, cur)
	return groups
}
