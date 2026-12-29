# Pile

Pile stores [dragonfly](https://github.com/df-mc/dragonfly) worlds in one small
file per dimension. It is made for maps you ship and load often: lobbies,
minigame arenas, skyblock islands and structures.

- Saving the same content always produces the same file, so you can compare or
  version maps by hash.
- A minigame map can be loaded once and shared by many matches, each with its
  own changes.
- Blocks your server does not know are kept and written back unchanged.

Across 177 lobby, minigame and island maps, the same worlds took about 4 times
more space in dragonfly's leveldb format, after compacting the database. The
median map was 5 times larger there.

For a very large survival world that changes all the time, use dragonfly's own
leveldb provider instead.

## Usage

```
go get github.com/oriumgames/pile
```

```go
p, err := pile.Open("maps/lobby")
if err != nil {
	return err
}
w := world.Config{Provider: p}.New()
defer w.Close()
```

`maps/lobby` is a directory holding `overworld.pile`, and `nether.pile` and
`end.pile` if the world has them.

Close the world, not the provider. The world keeps loaded chunks to itself until
it saves, so closing only the provider loses their changes. If several worlds
share a provider, close the one you created first last, because closing it also
closes the provider.

To convert an existing leveldb world:

```
go install github.com/oriumgames/pile/cmd/pile@latest
pile convert worlds/lobby maps/lobby
```

If your server registers custom blocks, convert from your own code so that they
are known:

```go
n, err := pile.ImportMCDB("worlds/lobby", "maps/lobby", pile.Registry(reg))
```

`pile.ExportMCDB` converts back.

## Minigame maps

A template is a read-only world. Its instances read from it and keep their own
changes in memory.

```go
tmpl, err := pile.OpenTemplate("maps/bedwars")
if err != nil {
	return err
}

match := tmpl.Instance()
w := world.Config{Provider: match}.New()
// play the match
w.Close() // discards the changes
```

To keep an instance, call `w.Save()` and then `match.SaveAs("maps/edited")`
before closing the world.

## Structures

```go
s, err := pile.LoadStructure("structures/house.pile")
if err != nil {
	return err
}
tx.BuildStructure(pos, s)                            // into a running world
err = s.Rotate(1).PasteInto(p, world.Overworld, pos) // into a provider
```

Both place blocks with their data, such as chest contents. Only `PasteInto` places
entities. `pile.ExtractStructure` cuts a structure out of a world, and
`pile.LoadStructureLibrary` loads a directory of them.

## Building maps in code

```go
b := pile.NewBuilder(nil, world.Overworld.Range())
b.Fill(cube.Pos{0, 60, 0}, cube.Pos{31, 63, 31}, block.Stone{})
err := b.Save("maps/arena")
```

`b.Provider()` returns the result as an in-memory world instead. `pile.NewMemory`
gives you an empty one.

## Storing your own data

A world and each of its chunks can carry a byte slice of your choosing, such as
spawn points or regions encoded as JSON.

```go
p.SetUserData(data)
err := p.SetChunkUserData(chunkPos, world.Overworld, data)
```

Pile never reads this data. If you move a world with `pile move`, you have to
update any coordinates in it yourself.

## Snapshots

```go
w.Save()
err := p.Snapshot("before-event")
```

Call `w.Save()` first, or the snapshot misses changes the world still holds.
`p.Rollback("before-event")` restores it. Close the world before rolling back,
or its next save overwrites the restored chunks.

`p.AutoSave(interval)` saves the provider in the background and returns a
function that stops it.

## Large worlds

By default pile keeps the whole world in memory and rewrites the file on every
save. For large worlds, or worlds that save often, open them in append mode:

```go
p, err := pile.Open("maps/city", pile.AppendMode())
```

Chunks are then read when needed and saves add to the end of the file. When the
world closes, the file is rewritten if old chunks take up too much of it. Two
append mode files can differ even when their content is the same, so compare them
with `pile hash`.

Convert an existing world with `pile mode maps/city indexed`, or back with
`solid`.

A save interrupted by a crash falls back to the last complete one. If the newest
save is damaged in any other way, `Open` returns `pile.ErrDamaged` rather than
loading older chunks without telling you. `pile.RecoverDamaged()` accepts the
older state and keeps a copy of the damaged file.

## Worlds from other people

A file of about a kilobyte can validly decode into more than a gigabyte. Set a
limit before opening worlds you did not make:

```go
p, err := pile.Open(dir, pile.ReadOnly(), pile.MaxDecodedBytes(256<<20))
```

A world over the limit fails with `format.ErrDecodeBudget`. That does not mean
it is corrupt. The limit is an estimate, so leave some headroom. It does not
limit CPU time, so avoid decoding many of these at once.

The checksums in a file detect accidental damage. They do not prove who made it.

## Upgrading dragonfly

Pile reads dragonfly's chunk memory directly. If a dragonfly release changes that
layout, pile panics at startup instead of writing bad data, so pin your dragonfly
version and test before upgrading.

Block states saved under an older Minecraft version are upgraded on load. Run
`pile check maps/lobby` after an upgrade to list any that no longer resolve.

## More

- [Command-line tool](cmd/pile/readme.md): render, compare, patch, move, prune
  and edit worlds.
- [API reference](https://pkg.go.dev/github.com/oriumgames/pile), including every
  option for `pile.Open`.
- [`format` package](format/readme.md), for tools that read files directly.
- [File format specification](format/format.md).

Pile is based on ideas from [Polar](https://github.com/hollow-cube/polar).
MIT licensed, see [license.md](license.md).
