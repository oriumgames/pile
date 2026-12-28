package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime/debug"

	"github.com/df-mc/dragonfly/server/world"
	"github.com/df-mc/dragonfly/server/world/chunk"
	"github.com/oriumgames/pile"
	"github.com/oriumgames/pile/format"
)

// cmdHash prints the content identity of worlds or single files. With several
// arguments it exits 1 if they differ.
func cmdHash(args []string) error {
	fs := flag.NewFlagSet("hash", flag.ContinueOnError)
	limit := addDecodeLimit(fs)
	quiet := fs.Bool("quiet", false, "print nothing; exit 1 if the arguments differ")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New("usage: pile hash [--quiet] [--max-decoded n] <dir|file> [<dir|file>...]")
	}
	world.DefaultBlockRegistry.Finalize()
	reg := world.DefaultBlockRegistry

	var first map[string]uint64
	same := true
	for _, arg := range fs.Args() {
		hashes, err := hashTarget(arg, reg, limit)
		if err != nil {
			return fmt.Errorf("%s: %w", arg, err)
		}
		if first == nil {
			first = hashes
		} else if !sameHashes(first, hashes) {
			same = false
		}
		if *quiet {
			continue
		}
		if fs.NArg() > 1 {
			fmt.Printf("%s:\n", arg)
		}
		for _, name := range sortedKeys(hashes) {
			fmt.Printf("  %-10s %016x\n", name, hashes[name])
		}
	}
	if !same {
		// Differing is an answer, not a failure, so scripts get a status code
		// and no message.
		os.Exit(1)
	}
	return nil
}

// hashTarget returns the content identity of every dimension of a world
// directory, or of a single file under the key "file". The identity is
// format.ContentHash, which does not depend on the compressor, the compression
// level or the storage mode, so an indexed world and a solid world holding the
// same columns hash the same.
func hashTarget(path string, reg world.BlockRegistry, limit decodeLimit) (map[string]uint64, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	out := map[string]uint64{}
	if !st.IsDir() {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		// A structure, or a solid world file, hashes as it stands.
		_, err = format.ReadMeta(data, limit.readOpts()...)
		if errors.Is(err, format.ErrDecodeBudget) {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if err == nil {
			h, err := format.ContentHash(data, reg, limit.readOpts()...)
			if err != nil {
				return nil, err
			}
			out["file"] = h
			return out, nil
		}
		// An indexed file has no canonical bytes of its own (§5), so its
		// identity is that of the world it decodes into.
		return nil, errors.New("indexed files are hashed as part of their world directory, not on their own")
	}

	wf, err := pile.LoadWorldFiles(path, reg, limit.providerOpts()...)
	if err != nil {
		return nil, err
	}
	for _, df := range wf.Dims {
		h, err := canonicalDimHash(wf, df, reg)
		if err != nil {
			return nil, err
		}
		out[dimName(df.Dim)] = h
	}
	return out, nil
}

// canonicalDimHash re-encodes one dimension as a canonical solid file and
// hashes it. The stored bytes cannot be hashed directly: an indexed file's
// depend on its history, and a solid file's on the compressor.
func canonicalDimHash(wf *pile.WorldFiles, df pile.DimFile, reg world.BlockRegistry) (uint64, error) {
	var buf bytes.Buffer
	d := &format.WorldData{
		Settings: wf.Settings, UserData: wf.UserData,
		Columns: df.Columns,
	}
	if err := format.WriteWorld(&buf, d, reg, format.Options{Compression: format.CompressionNone}); err != nil {
		return 0, err
	}
	return format.ContentHash(buf.Bytes(), reg)
}

func sameHashes(a, b map[string]uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func sortedKeys(m map[string]uint64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func dimName(d world.Dimension) string {
	switch d {
	case world.Nether:
		return "nether"
	case world.End:
		return "end"
	}
	return "overworld"
}

// cmdVersion prints the versions a bug report needs: pile, the wire format and
// dragonfly.
func cmdVersion(args []string) error {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	fmt.Printf("pile          %s\n", moduleVersion("github.com/oriumgames/pile"))
	fmt.Printf("wire format   v%d", format.Version)
	if format.Version == format.FrozenVersion {
		fmt.Print(" (frozen)")
	}
	fmt.Println()
	fmt.Printf("block version %d\n", chunk.CurrentBlockVersion)
	fmt.Printf("dragonfly     %s\n", moduleVersion("github.com/df-mc/dragonfly"))
	return nil
}

// moduleVersion reports a module's version from the embedded build info. A
// binary without that information gets a fallback that cannot be mistaken for a
// version.
func moduleVersion(path string) string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "(unknown: no build info)"
	}
	if bi.Main.Path == path && bi.Main.Version != "" {
		return bi.Main.Version
	}
	for _, dep := range bi.Deps {
		if dep.Path == path {
			if dep.Replace != nil {
				return dep.Replace.Version + " (replaced)"
			}
			return dep.Version
		}
	}
	return "(unknown: not in build info)"
}
