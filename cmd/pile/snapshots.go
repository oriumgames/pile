package main

import (
	"errors"
	"flag"
	"fmt"
	"slices"

	"github.com/oriumgames/pile"
)

// cmdSnapshot saves the world's current state as a named snapshot. move, prune,
// replace, edit and apply also take snapshots, named pre-<command>.
func cmdSnapshot(args []string) error {
	fs := flag.NewFlagSet("snapshot", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return errors.New("usage: pile snapshot <world> <name>")
	}
	dir, name := fs.Arg(0), fs.Arg(1)
	p, err := pile.Open(dir)
	if err != nil {
		return err
	}
	if err := p.Snapshot(name); err != nil {
		_ = p.Close()
		return err
	}
	if err := p.Close(); err != nil {
		return err
	}
	fmt.Printf("snapshot %q taken of %s\n", name, dir)
	return nil
}

func cmdSnapshots(args []string) error {
	fs := flag.NewFlagSet("snapshots", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: pile snapshots <world>")
	}
	dir := fs.Arg(0)
	// Read-only, so that listing cannot create or save anything.
	p, err := pile.Open(dir, pile.ReadOnly())
	if err != nil {
		return err
	}
	defer func() { _ = p.Close() }()
	names, err := p.Snapshots()
	if err != nil {
		return err
	}
	if len(names) == 0 {
		fmt.Printf("%s has no snapshots\n", dir)
		return nil
	}
	for _, n := range names {
		fmt.Println(n)
	}
	return nil
}

func cmdRollback(args []string) error {
	fs := flag.NewFlagSet("rollback", flag.ContinueOnError)
	keep := fs.String("backup", "pre-rollback", "snapshot the current state under this name first; empty to skip")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return errors.New("usage: pile rollback [--backup name] <world> <name>")
	}
	dir, name := fs.Arg(0), fs.Arg(1)
	p, err := pile.Open(dir)
	if err != nil {
		return err
	}
	// Back up the current state, so that rolling back to the wrong snapshot can
	// be undone. Look the requested name up first, because the backup replaces
	// pre-rollback: a mistyped name must not cost the previous backup, and
	// restoring pre-rollback itself must not overwrite the state asked for.
	names, err := p.Snapshots()
	if err != nil {
		_ = p.Close()
		return err
	}
	if !slices.Contains(names, name) {
		_ = p.Close()
		return fmt.Errorf("%s has no snapshot %q", dir, name)
	}
	if *keep == name {
		for i := 2; slices.Contains(names, *keep); i++ {
			*keep = fmt.Sprintf("%s-%d", name, i)
		}
	}
	if *keep != "" {
		if err := p.Snapshot(*keep); errors.Is(err, pile.ErrNoWorldFiles) {
			*keep = "" // an empty world has no state to lose
		} else if err != nil {
			_ = p.Close()
			return fmt.Errorf("taking the %q backup first: %w", *keep, err)
		}
	}
	if err := p.Rollback(name); err != nil {
		_ = p.Close()
		return err
	}
	if err := p.Close(); err != nil {
		return err
	}
	fmt.Printf("rolled %s back to %q", dir, name)
	if *keep != "" {
		fmt.Printf(" (previous state kept as %q)", *keep)
	}
	fmt.Println()
	return nil
}

func cmdDeleteSnapshot(args []string) error {
	fs := flag.NewFlagSet("unsnapshot", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 2 {
		return errors.New("usage: pile unsnapshot <world> <name>")
	}
	dir, name := fs.Arg(0), fs.Arg(1)
	p, err := pile.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = p.Close() }()
	if err := p.DeleteSnapshot(name); err != nil {
		return err
	}
	fmt.Printf("deleted snapshot %q of %s\n", name, dir)
	return nil
}
