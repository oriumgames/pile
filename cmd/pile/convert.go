package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/oriumgames/pile"
)

func cmdConvert(c *call) error {
	if err := c.parse(2, 2); err != nil {
		return err
	}
	from, to := c.path[0], c.path[1]
	if !pile.IsMCDB(from) {
		if st, err := os.Stat(from); err == nil && st.IsDir() {
			if _, err := c.read(from); err != nil {
				return fmt.Errorf("%s is not a leveldb world, because it has no level.dat; as a pile world: %w", from, err)
			}
		}
		n, err := pile.ExportMCDB(from, to, c.options()...)
		if err != nil {
			return err
		}
		printf("converted %s: %s\n", plural(n, "chunk"), to)
		p, err := c.read(from)
		if err != nil {
			return err
		}
		defer p.Close()
		if len(p.UserData()) > 0 || len(p.AllMarkers()) > 0 {
			printf("leveldb worlds have no place for user data and markers; they are only in %s\n", from)
		}
		return nil
	}
	n, err := pile.ImportMCDB(from, to, c.options()...)
	left := errors.Is(err, pile.ErrLeftOut)
	if left {
		printf("%s\n", strings.ReplaceAll(err.Error(), "pile: ", ""))
	} else if err != nil {
		return err
	}
	printf("converted %s: %s\n", plural(n, "chunk"), to)
	p, err := c.read(to)
	if err != nil {
		return err
	}
	defer p.Close()
	unknown, err := unknownStates(p, nil, nil)
	if err != nil {
		return err
	}
	if n := len(unknown); n > 0 {
		printf("%s not known to this version of pile; they are kept, and `pile check %s` lists them\n", plural(n, "block state"), to)
	}
	if left {
		return fmt.Errorf("%s was made, but something is missing, see above", to)
	}
	return nil
}

// dimensionNames is the --dim flag of upgrade: 1000=my:dimension.
type dimensionNames map[int]string

func (d dimensionNames) String() string { return "" }

func (d dimensionNames) Set(s string) error {
	n, name, ok := strings.Cut(s, "=")
	id, err := strconv.Atoi(n)
	if !ok || err != nil || name == "" {
		return fmt.Errorf("%q is not of the form 1000=my:dimension", s)
	}
	d[id] = name
	return nil
}

func cmdUpgrade(c *call) error {
	dims := dimensionNames{}
	rec := c.Bool("recover", false, "accept a file whose newest state is damaged, using the one before it")
	c.Var(dims, "dim", "name of a custom dimension: 1000=my:dimension for dim1000.pile")
	if err := c.parse(1, 2); err != nil {
		return err
	}
	to := ""
	if len(c.path) == 2 {
		to = c.path[1]
	}
	r, err := pile.Upgrade(c.path[0], to, pile.UpgradeOptions{Dimensions: dims, Recover: *rec}, c.options()...)
	if err != nil {
		return err
	}
	printf("upgraded %s: %s (%d bytes, before %d)\n", plural(r.Chunks, "chunk"), r.Path, r.NewSize, r.OldSize)
	if len(r.Snapshots) > 0 {
		printf("upgraded snapshots: %s\n", strings.Join(r.Snapshots, ", "))
	}
	for _, s := range r.Skipped {
		printf("not upgraded: %s\n", s)
	}
	for _, f := range r.Unfinished {
		printf("%s ends with a save that was not finished; the one before it was used\n", f)
	}
	for _, f := range r.Recovered {
		printf("%s was damaged; an earlier state of it was used\n", f)
	}
	switch {
	case r.Structure && r.Backup != "":
		printf("the old file is now %s\n", r.Backup)
	default:
		printf("%s was not changed; delete it when you no longer need it\n", c.path[0])
	}
	return nil
}

func cmdRepair(c *call) error {
	if err := c.parse(2, 2); err != nil {
		return err
	}
	r, err := pile.Repair(c.path[0], c.path[1], c.options()...)
	if err != nil {
		return err
	}
	printf("saved %s: %s\n", plural(r.Chunks, "chunk"), c.path[1])
	printChunks := func(chunks []pile.DamagedChunk) {
		for i, d := range chunks {
			if i == 20 {
				printf("  and %d more\n", len(chunks)-i)
				break
			}
			printf("  (%d,%d) %s\n", d.X, d.Z, d.Dimension)
		}
	}
	if len(r.Older) > 0 {
		printf("%s from an earlier save, because the newest copy is damaged:\n", plural(len(r.Older), "chunk"))
		printChunks(r.Older)
	}
	if len(r.Lost) > 0 {
		printf("%s lost:\n", plural(len(r.Lost), "chunk"))
		printChunks(r.Lost)
	}
	switch {
	case r.WorldDataLost:
		printf("lost: the name, spawn and all other settings, the markers and the user data\n")
	case r.WorldDataOlder:
		printf("the settings, markers and user data may be from an earlier save\n")
	}
	if r.Entities > 0 {
		printf("%d entities and block entities were left out, because their data is damaged\n", r.Entities)
	}
	if r.ListDamaged {
		printf("the list of chunks was damaged, so chunks that were deleted may be back, and lost ones are not known\n")
	}
	return nil
}
