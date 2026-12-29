# Pile

Pile stores [dragonfly](https://github.com/df-mc/dragonfly) worlds. A world is one
small file with all its dimensions, from a skyblock island to a survival world
with a million chunks. Pile files can also hold structures, which you cut out,
turn and paste.

- Saving adds only what changed to a large file. Files up to 1 MiB are written anew
  and replaced at once. A crash while saving never damages what was saved before.
- Named markers hold your spawn points, areas and paths. They move and turn with
  the blocks.
- A minigame map can be loaded once and shared by many matches, each with its own
  changes.
- Blocks your server does not know are kept and written back unchanged.
- Saving the same content to a new file always gives the same file.

Across 92 minigame and island maps, the same worlds took about 7 times more space in
dragonfly's leveldb format, after compacting the database.

## Usage

```
go get github.com/oriumgames/pile
```

```go
p, err := pile.Open("maps/lobby.pile")
if err != nil {
	return err
}
w := world.Config{Provider: p}.New()
defer w.Close()
```

If there is no such file, a new world starts, and the first save makes the file.

Close the world, not the provider. The world keeps loaded chunks to itself until
it saves, so closing only the provider loses their changes. If several worlds
share a provider, such as an overworld and a nether, close the one you created
first last, because closing it also closes the provider.

To convert a leveldb world, or a world of pile version 2:

```
go install github.com/oriumgames/pile/cmd/pile@latest
pile convert worlds/lobby maps/lobby.pile
pile upgrade maps/lobby
```

`pile.ImportMCDB`, `pile.ExportMCDB` and `pile.Upgrade` do the same from code.
Custom blocks need no preparation: blocks that the program does not know are kept
for the server that does.

## Saving

`w.Save()` hands loaded chunks to the provider, and `p.Save()` writes them to
disk. `w.Close()` does both. While the server runs, both have to happen again and
again. For worlds that players change, use this:

```go
p, err := pile.Open("islands/42.pile",
	pile.KeepSnapshots(6*time.Hour, 8),
	pile.OnSaveError(func(err error) { log.Error("island 42 is not saved", "err", err) }),
)
if err != nil {
	return err
}
stop := p.AutoSave(time.Minute)
w := world.Config{Provider: p, SaveInterval: time.Minute}.New()

// when the island is no longer needed
w.Close()
if err := p.Close(); err != nil { // tells whether the last save worked
	log.Error("island 42 is still open", "err", err) // AutoSave tries again
	return err
}
stop()
```

`w.Close()` closes the provider too, but dragonfly only logs an error of that. If the
last save fails, because the disk is full for example, the world stays open and
`AutoSave` repeats it until it works. A second `p.Close()` does nothing if all is well.

Without `SaveInterval`, dragonfly keeps changes to itself for up to 10 minutes, and
`AutoSave` cannot save what it does not have.

After a crash or power cut, the world is as it was at the last finished save. A save
that did not finish is ignored. If a disk error or a full disk makes a save fail,
the changes stay in memory and the next save tries again.

Pile cannot know what else belongs together. If inventories are in a database, save
them at the same moment as the world, or a crash can duplicate or lose items.

A world can be open for writing only once, in all programs together. A second
`pile.Open` fails with `pile.ErrInUse` until the first is closed, or its program has
ended. So wait for `w.Close()` before you open an island again. Any number can open it
with `pile.ReadOnly()`. On Windows and some network drives this works only within one
program. There, a save fails with `pile.ErrChanged` if another program saved in the
meantime, instead of deleting its changes.

Old copies of changed chunks stay in the file until they take up half of it. Then
the next save writes the file anew. `pile compact` does it at once.

A provider keeps up to 64 MiB of chunks in memory. `pile.MemoryLimit` changes
that.

## Markers

A marker is a name with a value of any type of yours:

```go
type Spawn struct {
	At   pile.Pos
	Look pile.Facing
	Team string
}

err := pile.SetMarkers(p, "spawn", []Spawn{
	{At: pile.Pos{0.5, 65, 0.5}, Look: pile.Facing{90, 0}, Team: "red"},
})
spawns, err := pile.Markers[Spawn](p, "spawn")
```

Five types tell pile what a value means in the world: `Pos`, `Block`, `Box`,
`Facing` and `Vector`. They can be anywhere in a value, also in lists and maps, so
a camera path is a `[]pile.Pos`. When you move a world or turn a structure, pile
changes them along with the blocks and leaves the rest alone.

`p` stands for the overworld. Use `p.In(world.Nether)` for other dimensions.
Structures have markers too. `pile edit` shows markers as text, and `pile render`
draws them on a map.

For anything else, a world and each of its chunks can carry bytes of your
choosing. Pile never looks at them:

```go
p.SetUserData(data)
err := p.SetChunkUserData(chunkPos, world.Overworld, data)
```

## Minigame maps

A template is a read-only world. Its instances read from it and keep their own
changes in memory.

```go
tmpl, err := pile.OpenTemplate("maps/bedwars.pile")
if err != nil {
	return err
}

match := tmpl.Instance()
w := world.Config{Provider: match}.New()
// play the match
w.Close() // discards the changes
```

To keep an instance, call `w.Save()` and then `match.SaveAs("maps/edited.pile")`
before closing the world.

## Structures

```go
s, err := pile.LoadStructure("structures/house.pile")
if err != nil {
	return err
}
if s, err = s.Rotate(1); err != nil { // a quarter turn clockwise
	return err
}
tx.BuildStructure(pos.Add(s.Origin()), s)  // into a running world
err = s.PasteInto(p, world.Overworld, pos) // into a provider
```

Both place blocks with their data, such as chest contents. Only `PasteInto` places
entities and markers. The origin is the offset from the position to the lowest
corner. It is 0 until you set it or turn the structure. `pile.ExtractStructure` cuts a structure out of a world, and
`pile.LoadStructureLibrary` loads a directory of them.

## Building maps in code

```go
b := pile.NewBuilder(nil, world.Overworld.Range())
b.Fill(cube.Pos{0, 60, 0}, cube.Pos{31, 63, 31}, block.Stone{})
err := b.Save("maps/arena.pile")
```

`b.Provider()` returns the result as a world in memory instead. `pile.NewMemory`
gives you an empty one, and `pile.OpenBytes` one from the bytes of a file.

## Snapshots

```go
w.Save()
err := p.Snapshot("before-event")
```

Call `w.Save()` first, or the snapshot misses changes the world still holds.
`p.Rollback("before-event")` restores it. `pile.KeepSnapshots` makes them by
itself, and checks each one before it deletes an old one. Close the world before rolling back, or
its next save writes over the restored chunks. The snapshots of `maps/lobby.pile`
are ordinary worlds in `maps/lobby.snapshots`.

## Damaged files

Every part of a file has a checksum. If some chunks are damaged, loading them
fails with an error that matches `pile.ErrCorrupt`. Everything else works, and
saves keep the damaged data as it is.

If the start or the newest save of the file is damaged, `pile.Open` returns
`pile.ErrDamaged` instead of quietly going back to an older save.

For a world that does not open any more, `pile rollback maps/lobby.pile <name>` or
`pile.RestoreSnapshot` brings a snapshot back and keeps the damaged file.

`pile verify` lists what is damaged. `pile repair` writes a new file with all that
can be read, using older copies of chunks where the file still has them.

A chunk that could not be loaded is never replaced by what the server has in its
place. An entity that cannot be stored, such as one with text that is too long, is
left out. The rest of its chunk is saved, and dragonfly logs what is missing.

Dragonfly itself drops entities of types that are not in `world.Config.Entities` when it
loads a chunk, and pile cannot see that. So register all entity types before you open a
world, or they are gone once their chunk is saved.

Checksums detect accidents. They do not prove who made a file. And no file is safe
from a broken disk: keep copies on another machine.

## Worlds from other people

A file of a few kilobytes can validly fill gigabytes of memory. Set a limit before
you open worlds you did not make:

```go
p, err := pile.OpenBytes(data, pile.ReadOnly(), pile.MaxDecodedBytes(64<<20))
```

It applies to each group of up to 128 chunks. A group over the limit fails with
`pile.ErrDecodeBudget`, which does not mean that it is damaged.

## New Minecraft versions

Blocks saved under an older Minecraft version are updated when they are loaded.
Run `pile check maps/lobby.pile` after an update of dragonfly to list any that it
does not know.

## More

- [Command-line tool](cmd/pile/readme.md): render, compare, patch, move, prune and
  edit worlds.
- [API reference](https://pkg.go.dev/github.com/oriumgames/pile), with every option
  for `pile.Open`.
- [`format` package](format/readme.md), for tools that work on single chunks.
- [File format](format/format.md): every byte, with example files, to write a
  reader in another language.

Pile is based on ideas from [Polar](https://github.com/hollow-cube/polar). MIT
licensed, see [license.md](license.md).
