package main

import (
	"errors"
	"fmt"
	"slices"

	"github.com/oriumgames/pile"
)

func cmdSnapshot(c *call) error {
	if err := c.parse(2, 2); err != nil {
		return err
	}
	p, err := c.open(c.path[0])
	if err != nil {
		return err
	}
	defer p.Close()
	if err := p.Snapshot(c.path[1]); err != nil {
		return err
	}
	printf("kept %s as snapshot %s\n", c.path[0], c.path[1])
	return nil
}

func cmdSnapshots(c *call) error {
	if err := c.parse(1, 1); err != nil {
		return err
	}
	p, broken := c.read(c.path[0])
	if broken == nil {
		_ = p.Close()
	} else if !damaged(broken) {
		return broken
	}
	names, err := pile.Snapshots(c.path[0])
	if len(names) == 0 && broken != nil {
		return broken
	}
	for _, name := range names {
		printf("%s\n", name)
	}
	return err
}

func cmdRollback(c *call) error {
	backup := c.String("backup", "pre-rollback", "keep the world as it is now as a snapshot with this name; empty for none")
	if err := c.parse(2, 2); err != nil {
		return err
	}
	name, keep := c.path[1], *backup
	p, err := c.open(c.path[0])
	if damaged(err) {
		if err := pile.RestoreSnapshot(c.path[0], name); err != nil {
			return err
		}
		printf("%s was damaged and is now snapshot %s; the damaged file is next to it, with .damaged at the end\n", c.path[0], name)
		return nil
	}
	if err != nil {
		return err
	}
	defer p.Close()
	names, err := p.Snapshots()
	if err != nil {
		return err
	}
	// Taking the backup replaces an earlier one, so do it only when the rollback
	// can happen, and never replace the snapshot that is asked for.
	if !slices.Contains(names, name) {
		return fmt.Errorf("%s has no snapshot %s", c.path[0], name)
	}
	if keep == name {
		for i := 2; slices.Contains(names, keep); i++ {
			keep = fmt.Sprintf("%s-%d", name, i)
		}
	}
	if keep != "" {
		if err := p.Snapshot(keep); err != nil {
			return err
		}
	}
	if err := p.Rollback(name); err != nil {
		return err
	}
	printf("%s is as in snapshot %s again\n", c.path[0], name)
	if keep != "" {
		printf("the state before is snapshot %s\n", keep)
	}
	return nil
}

// damaged reports whether a world cannot be opened because its file is broken.
func damaged(err error) bool {
	return errors.Is(err, pile.ErrDamaged) || errors.Is(err, pile.ErrCorrupt)
}

func cmdUnsnapshot(c *call) error {
	if err := c.parse(2, 2); err != nil {
		return err
	}
	p, err := c.open(c.path[0])
	if err != nil {
		return err
	}
	defer p.Close()
	if err := p.DeleteSnapshot(c.path[1]); err != nil {
		return err
	}
	printf("deleted snapshot %s\n", c.path[1])
	return nil
}
