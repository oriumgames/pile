package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/oriumgames/pile"
	"github.com/oriumgames/pile/format"
	"github.com/oriumgames/pile/internal/staging"
)

func cmdCompact(args []string) error {
	fs := flag.NewFlagSet("compact", flag.ContinueOnError)
	limit := addDecodeLimit(fs)
	recoverDamaged := fs.Bool("recover", false, "accept the older state of a damaged file, keeping the original as <file>.damaged")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: pile compact [--recover] [--max-decoded n] <dir|file>")
	}
	files, err := pileFiles(fs.Arg(0))
	if err != nil {
		return err
	}
	world.DefaultBlockRegistry.Finalize()
	for _, f := range files {
		mode, err := pile.FileMode(f)
		if err != nil {
			return err
		}
		if mode != format.ModeIndexed {
			// "already canonical" is a claim about the file, so the file has to
			// be read before it is made. pile.FileMode checks the magic and
			// nothing else, so twelve bytes of "PILE" followed by zeroes used to
			// be reported as a canonical solid world.
			data, err := os.ReadFile(f)
			if err != nil {
				return err
			}
			if _, err := format.ReadMeta(data, limit.readOpts()...); err != nil {
				return fmt.Errorf("%s: %w", f, err)
			}
			fmt.Printf("%s: solid file, already canonical\n", f)
			continue
		}
		before, _ := os.Stat(f)
		w, err := format.OpenIndexed(f, world.DefaultBlockRegistry, false, limit.readOpts()...)
		if err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}
		if damage := w.Damage(); damage != nil {
			// Compaction keeps what the adopted checkpoint names and drops the
			// rest, and the rest is everything the damage hid.
			if !*recoverDamaged {
				n := w.ChunkCount()
				_ = w.Close()
				return fmt.Errorf("%s: damaged: %w\nan older checkpoint holds %d chunks; restore a backup, or pass --recover to keep only those", f, damage, n)
			}
			keep, err := staging.KeepDamaged(f)
			if err != nil {
				_ = w.Close()
				return fmt.Errorf("%s: keep a copy of the damaged file: %w", f, err)
			}
			fmt.Printf("%s: damaged, recovering %d chunks from an older checkpoint; original kept as %s\n", f, w.ChunkCount(), keep)
		}
		ratio := w.GarbageRatio()
		if err := w.Compact(); err != nil {
			_ = w.Close()
			return fmt.Errorf("%s: %w", f, err)
		}
		if err := w.Close(); err != nil {
			return err
		}
		after, _ := os.Stat(f)
		fmt.Printf("%s: compacted (garbage %.0f%%, %d -> %d bytes)\n", f, ratio*100, before.Size(), after.Size())
	}
	return nil
}

func cmdMode(args []string) error {
	fs := flag.NewFlagSet("mode", flag.ContinueOnError)
	limit := addDecodeLimit(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 || (fs.Arg(1) != "solid" && fs.Arg(1) != "indexed") {
		return errors.New("usage: pile mode <dir|file> <solid|indexed> [--max-decoded n]")
	}
	files, err := pileFiles(fs.Arg(0))
	if err != nil {
		return err
	}
	reg := world.DefaultBlockRegistry
	reg.Finalize()
	want := fs.Arg(1)
	wantIndexed := want == "indexed"

	for _, f := range files {
		mode, err := pile.FileMode(f)
		if err != nil {
			return err
		}
		if (mode == format.ModeIndexed) == wantIndexed {
			fmt.Printf("%s: already %s\n", f, want)
			continue
		}
		tmp := f + ".mode"
		_ = os.Remove(tmp)
		if wantIndexed {
			err = solidToIndexed(f, tmp, reg, limit)
		} else {
			err = indexedToSolid(f, tmp, reg, limit)
		}
		if err != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("%s: %w", f, err)
		}
		if err := staging.PreserveMode(tmp, f); err != nil {
			return err
		}
		if err := os.Rename(tmp, f); err != nil {
			return err
		}
		fmt.Printf("%s: converted to %s\n", f, want)
	}
	return nil
}

func solidToIndexed(src, dst string, reg world.BlockRegistry, limit decodeLimit) error {
	file, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	d, err := format.ReadWorld(file, reg, limit.readOpts()...)
	if err != nil {
		return err
	}
	// Mode conversion preserves everything the header says. Which dimension
	// the file is is not among that: it is the file's name, and mode
	// conversion writes to the name it was given.
	w, err := format.CreateIndexed(dst, reg, format.Options{
		Compression: format.CompressionDefault,
	})
	if err != nil {
		return err
	}
	for _, c := range d.Columns {
		if err := w.Store(c); err != nil {
			_ = w.Close()
			return err
		}
	}
	if err := w.SetMeta(d.Settings, d.UserData); err != nil {
		_ = w.Close()
		return err
	}
	return w.Close()
}

func indexedToSolid(src, dst string, reg world.BlockRegistry, limit decodeLimit) error {
	w, err := openIndexed(src, reg, true, limit)
	if err != nil {
		return err
	}
	defer w.Close()
	d := &format.WorldData{}
	d.Settings, d.UserData = w.Meta()
	for _, k := range w.Positions() {
		c, err := w.Column(k[0], k[1])
		if err != nil {
			return err
		}
		d.Columns = append(d.Columns, c)
	}
	out, err := staging.Create(dst)
	if err != nil {
		return err
	}
	if err := format.WriteWorld(out, d, reg, format.Options{Compression: format.CompressionBest}); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
