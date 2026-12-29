// Command pile converts, inspects, edits and compares pile worlds and structures.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	_ "github.com/df-mc/dragonfly/server/block"       // register vanilla blocks
	_ "github.com/df-mc/dragonfly/server/world/biome" // register vanilla biomes
)

// stdout and stderr are replaced by tests.
var stdout, stderr io.Writer = os.Stdout, os.Stderr

// errNo makes the program end with status 1 without a message: the answer to a
// question is no, as when two worlds differ.
var errNo = errors.New("no")

type command struct {
	name, args string
	help       string
	run        func(c *call) error
}

// commands are listed by `pile help` in this order. An empty name starts a
// section.
var commands = []command{
	{help: "Convert"},
	{"convert", "<from> <to>", "convert a leveldb world to pile or back", cmdConvert},
	{"upgrade", "[--recover] [--dim n=name] <world|structure> [new file]", "convert a world or structure of pile version 2", cmdUpgrade},

	{help: "Look"},
	{"inspect", "<file>", "print settings, sizes and markers", cmdInspect},
	{"verify", "<file>", "read everything and report damage", cmdVerify},
	{"stats", "<file>", "count chunks, entities and more", cmdStats},
	{"blocks", "[--custom] [--quiet] <file|leveldb world>", "list the blocks used, with their properties", cmdBlocks},
	{"check", "[--allow ns,ns] <file>", "list blocks that this version does not know", cmdCheck},
	{"hash", "[--quiet] <file>...", "print a number that is equal for equal content", cmdHash},
	{"diff", "<old world> <new world>", "list changed chunks, settings and markers", cmdDiff},
	{"render", "[-o map.png] [--dim d] [--bg #rrggbb] [--bounds x1,z1,x2,z2] [--no-markers] <world>", "draw a map as PNG", cmdRender},

	{help: "Change"},
	{"edit", "[--print] [--apply file.json] [--no-backup] <world>", "edit settings, markers and user data as text", cmdEdit},
	{"move", "(--by x,y,z | --spawn-to x,y,z | --center) [--clip] [--keep-user-data] [--dry-run] [--no-backup] <world>", "move everything in a world", cmdMove},
	{"replace", "(--from block | --unknown) [--to block] [--dry-run] [--no-backup] <world>", "replace blocks everywhere", cmdReplace},
	{"prune", "(--bounds x1,z1,x2,z2 | --empty) [--dry-run] [--no-backup] <world>", "delete chunks outside an area, or empty ones", cmdPrune},
	{"compact", "<world>", "write the file anew, as small as possible", cmdCompact},
	{"repair", "<damaged file> <new file>", "save what can still be read", cmdRepair},

	{help: "Structures"},
	{"extract", "--min x,y,z --max x,y,z [--dim d] [--skip-air] <world> <structure>", "cut a structure out of a world", cmdExtract},
	{"paste", "--at x,y,z [--dim d] [--skip-air] <structure> <world>", "put a structure into a world", cmdPaste},
	{"origin", "(--set x,y,z | --zero | --center) <structure>", "set the point a structure is pasted by", cmdOrigin},

	{help: "Snapshots"},
	{"snapshot", "<world> <name>", "keep a copy of a world", cmdSnapshot},
	{"snapshots", "<world>", "list the copies", cmdSnapshots},
	{"rollback", "[--backup name] <world> <name>", "bring a copy back", cmdRollback},
	{"unsnapshot", "<world> <name>", "delete a copy", cmdUnsnapshot},

	{help: "Share"},
	{"patch", "-o <patch> <old world> <new world>", "write the difference of two worlds to a file", cmdPatch},
	{"apply", "[--force] [--no-backup] <world> <patch>", "bring a world up to date with a patch", cmdApply},
	{"export", "[--dim d] <world> <directory>", "turn a world into a structure and a text file", cmdExport},
	{"import", "<directory> <world>", "make a world from an export", cmdImport},

	{help: "Other"},
	{"version", "", "print versions, for bug reports", cmdVersion},
}

func main() { os.Exit(run(os.Args[1:])) }

// run runs a command line and returns the exit status.
func run(args []string) int {
	if len(args) == 0 {
		usage()
		return 2
	}
	name := args[0]
	switch name {
	case "help", "-h", "--help":
		usage()
		return 0
	case "--version":
		name = "version"
	}
	for i := range commands {
		if commands[i].name != name || name == "" {
			continue
		}
		c := &call{cmd: &commands[i], args: args[1:], FlagSet: flag.NewFlagSet(name, flag.ContinueOnError)}
		c.SetOutput(io.Discard)
		switch err := commands[i].run(c); {
		case err == nil:
			return 0
		case errors.Is(err, errNo):
			return 1
		case errors.Is(err, flag.ErrHelp):
			c.usage()
			return 0
		default:
			fmt.Fprintln(stderr, "pile:", strings.ReplaceAll(strings.TrimPrefix(err.Error(), "pile: "), ": pile: ", ": "))
			if errors.As(err, new(usageError)) {
				c.usage()
				return 2
			}
			return 1
		}
	}
	fmt.Fprintf(stderr, "pile: there is no command %q; `pile help` lists them\n", name)
	return 2
}

func usage() {
	fmt.Fprintln(stderr, "usage: pile <command> [arguments]")
	for _, c := range commands {
		if c.name == "" {
			fmt.Fprintf(stderr, "\n%s\n", c.help)
			continue
		}
		fmt.Fprintf(stderr, "  %-11s %s\n", c.name, c.help)
	}
	fmt.Fprintln(stderr, "\n`pile <command> --help` shows the arguments of a command.")
}

// call is one run of a command.
type call struct {
	*flag.FlagSet
	cmd  *command
	args []string
	max  int64
	path []string // the arguments that are not flags
}

// usageError reports a command line that makes no sense.
type usageError struct{ string }

func (e usageError) Error() string { return e.string }

func (c *call) usage() {
	fmt.Fprintf(stderr, "usage: pile %s %s\n  %s\n", c.cmd.name, c.cmd.args, c.cmd.help)
	first := true
	c.VisitAll(func(f *flag.Flag) {
		if first {
			fmt.Fprintln(stderr)
			first = false
		}
		dash := "--"
		if len(f.Name) == 1 {
			dash = "-"
		}
		fmt.Fprintf(stderr, "  %-18s %s\n", dash+f.Name, f.Usage)
	})
}

// parse reads the flags, which may be anywhere on the line, and checks that there
// are least to most other arguments.
func (c *call) parse(least, most int) error {
	c.Var(sizeValue{&c.max}, "max-decoded", "refuse files that take more memory than this, such as 256MiB")
	for args := c.args; ; {
		if err := c.Parse(args); errors.Is(err, flag.ErrHelp) {
			return err
		} else if err != nil {
			return usageError{err.Error()}
		}
		if c.NArg() == 0 {
			break
		}
		c.path = append(c.path, c.Arg(0))
		args = c.Args()[1:]
	}
	if n := len(c.path); n < least || n > most {
		return usageError{fmt.Sprintf("wrong number of arguments for %s: %d", c.cmd.name, n)}
	}
	return nil
}
