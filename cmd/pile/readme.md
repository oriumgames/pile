# pile CLI

Converts, inspects, edits and distributes pile worlds and structures.

```sh
go install github.com/oriumgames/pile/cmd/pile@latest
```

A *world* is a directory that holds `overworld.pile` and, optionally,
`nether.pile` and `end.pile`. A command that takes `<dir|file>` works on every
`*.pile` file in a directory, or on one file. Files are replaced atomically: the
new content goes to a temporary file, which is then renamed over the old one.

**Flags come before the paths.** `pile prune --dry-run world` works.
`pile prune world --dry-run` does not: everything after the first path is read as
another path, and the command stops with a usage error.

## Commands

### Convert

| command | what it does |
|---------|--------------|
| `pile convert [--permissive] <src> <dst>` | Convert a leveldb world (mcdb) to pile, or a pile world to leveldb. The direction is detected from `<src>`. An existing leveldb destination is refused. `--permissive` accepts blocks this build does not know; see [Worlds with custom blocks](#worlds-with-custom-blocks). |
| `pile mode <dir\|file> <solid\|indexed>` | Switch files between solid mode (small worlds, rewritten on every save) and indexed mode (large worlds, appended to). |

These commands open solid worlds only: `convert` (from pile), `edit`, `extract`,
`paste`, `export`, `replace` and the snapshot commands. Run `pile mode <world> solid`
first if the world is indexed, and `pile mode <world> indexed` afterwards.

### Inspect

| command | what it does |
|---------|--------------|
| `pile inspect <file.pile>` | Print the header, flags, settings and sizes without decoding chunks. Indexed files also show generation, chunk count and garbage ratio. |
| `pile verify <dir\|file>` | Decode everything and check every hash. On a directory, also warn when the dimension files carry different metadata. |
| `pile stats <dir\|file>` | Count chunks, sections and entities, and print bytes per chunk. |
| `pile check [--allow ns,ns] <dir\|file>` | List block states this build cannot resolve; they would load as placeholder blocks. Exits 1 if there are any. `--allow` names namespaces that are expected to be unknown. |
| `pile blocks [--custom] [--quiet] <mcdb-world\|dir\|file>` | List the block identifiers a world uses and the values each property takes. It reads only the palettes, so it works on worlds `convert` cannot open. `--custom` leaves out `minecraft:` blocks. `--quiet` prints bare identifiers. |
| `pile hash [--quiet] <dir\|file> [<dir\|file>...]` | Print a content hash per dimension. Equal content gives an equal hash, whatever the compression or mode. With several arguments it exits 1 if they differ; `--quiet` prints nothing. |
| `pile render [-o map.png] [--dim d] [--bg #rrggbb] [--bounds x1,z1,x2,z2] <world>` | Draw a top-down PNG. The background is transparent unless `--bg` is set. `--bounds` draws one block box. |
| `pile version` | Print the pile, wire format and dragonfly versions. Include it in bug reports. |

### Maintain

| command | what it does |
|---------|--------------|
| `pile compact [--recover] <dir\|file>` | Rewrite indexed files without garbage. A file whose newest checkpoint is damaged is refused, because compacting would drop every chunk the damage hides. `--recover` accepts the older state and keeps the original as `<file>.damaged`. |
| `pile upgrade <dir\|file>` | Re-encode at the current Minecraft block version, so servers do not upgrade states on every load. |
| `pile prune (--bounds x1,z1,x2,z2 \| --empty) [--dry-run] [--no-backup] <world>` | Drop chunks outside a block box, chunks that hold nothing, or both. |

### Edit

| command | what it does |
|---------|--------------|
| `pile edit [--print] [--apply file.json] [--no-backup] <world>` | Open the settings and user data as JSON in `$VISUAL` or `$EDITOR`, and write back what you save. `--print` only prints the JSON. `--apply` reads it from a file. |
| `pile move (--by dx,dy,dz \| --spawn-to x,y,z \| --center) [--clip] [--dry-run] [--no-backup] [--keep-user-data] <world>` | Move a whole world: blocks, biomes, entities, block entities, scheduled updates and spawn. |
| `pile replace (--from name \| --unresolved) [--to name] [--dry-run] [--no-backup] <world>` | Replace blocks throughout a world. `--unresolved` takes every state this build cannot resolve. `--to` defaults to `minecraft:air`. |
| `pile extract --min x,y,z --max x,y,z [--dim d] [--skip-air] <world> <out.pile>` | Cut a region into a structure file, with its block entities and entities. |
| `pile paste --at x,y,z [--dim d] [--skip-air] <structure.pile> <world>` | Build a structure into a world. |
| `pile origin (--set x,y,z \| --zero \| --center) <structure.pile>` | Change a structure's paste anchor. The blocks are not touched. |

### Snapshots

| command | what it does |
|---------|--------------|
| `pile snapshot <world> <name>` | Save the current state in `snapshots/<name>`. |
| `pile snapshots <world>` | List snapshots. |
| `pile rollback [--backup name] <world> <name>` | Restore a snapshot. The current state is first kept as `pre-rollback`; `--backup ""` skips that. |
| `pile unsnapshot <world> <name>` | Delete a snapshot. |

`edit`, `move`, `replace`, `prune` and `apply` save the world in
`snapshots/pre-<command>` before they change it, unless you pass `--no-backup`.
Restoring `pre-rollback` keeps the current state as `pre-rollback-2`, or the next
free number.

### Distribute

| command | what it does |
|---------|--------------|
| `pile diff <world-a> <world-b>` | Report added, removed and modified chunks per dimension, and metadata changes. |
| `pile patch -o file.pilepatch <old> <new>` | Write a binary update that holds only the changes from `<old>` to `<new>`. |
| `pile apply [--force] [--no-backup] <world> <file.pilepatch>` | Apply an update. A world that does not match the patch's base is refused unless you pass `--force`. |
| `pile export [--dim d] <world> <out-dir>` | Unpack a world into `structure.pile` and an editable `data.json`. |
| `pile import <export-dir> <world-dir>` | Build a world from an export. An existing destination is refused. |

## Examples

Convert a leveldb world and check the result:

```sh
pile convert ./worlds/lobby ./maps/lobby
pile verify ./maps/lobby
pile stats ./maps/lobby
```

Move a world so that its spawn sits at the origin:

```sh
pile move --spawn-to 0,65,0 --dry-run ./maps/lobby
pile move --spawn-to 0,65,0 ./maps/lobby
```

Cut a building out as a structure anchored at its center:

```sh
pile extract --min -12,60,-12 --max 12,80,12 ./maps/lobby ./spawn.pile
pile origin --center ./spawn.pile
```

Ship an update as a patch:

```sh
pile patch -o lobby-v2.pilepatch ./maps/lobby-v1 ./maps/lobby-v2
pile apply /srv/maps/lobby lobby-v2.pilepatch
```

Change settings in a text editor:

```sh
pile export ./maps/lobby ./lobby-src
$EDITOR ./lobby-src/data.json
pile import ./lobby-src ./maps/lobby-new
```

## Files from other people

A small file can legally decode into gigabytes. Every command that decodes chunks
takes `--max-decoded`, a limit on the memory one file may use once decoded. It
accepts plain bytes or a suffix such as `64MiB`. The default is 5 GiB.

```sh
pile inspect suspect/overworld.pile
pile verify --max-decoded 64MiB suspect
```

A file over the limit is refused with a decode budget error. That error does not
mean the file is corrupt.

Hashes in a pile file detect corruption. They do not detect tampering.

## Worlds with custom blocks

`pile convert` stops at the first block state it does not know:

```
cannot get runtime ID of block state example:portal_side{...}
```

The error says which of two causes applies:

- **A block from a behaviour pack**, in a namespace other than `minecraft:`. Use
  `--permissive`, or convert in your own server as shown below.
- **An old `minecraft:` block.** Minecraft has since renamed or split it, as it did
  when `minecraft:carpet` became `minecraft:blue_carpet` and others. Open the world
  once in a current Minecraft, then convert it. `--permissive` also works, but the
  block stays a placeholder that does not render or behave.

`--permissive` registers every unknown state as a placeholder for the duration of
the conversion. The pile file stores each block by name and properties, so nothing
is lost: a server that registers the real block loads it from the same file.
Converting back to leveldb keeps the names too, and needs no flag. A biome this
build does not know does stop that direction, because leveldb stores biomes by
number.

If your server already registers the blocks, you can convert there instead:

```go
n, err := pile.ImportMCDB("./the-world", "./maps/lobby", pile.Registry(myRegistry))
```

`pile blocks --custom ./the-world` lists what the registry has to cover, with the
property values of each block. Declare all of them. Bedrock clients build their
block list from the declared properties, so a missing value shifts every block that
comes after it.

After conversion, `verify`, `stats`, `inspect`, `hash` and `blocks` work as usual.
Give `check` the pack's namespace, so that it reports only unexpected blocks:

```sh
pile check --allow example ./maps/lobby
```

To remove custom blocks instead of registering them:

```sh
pile check world
pile replace --unresolved --dry-run world
pile replace --unresolved world
pile replace --from example:portal_side --to minecraft:obsidian world
```

A bare identifier matches every state of the block. `name[k=v,k=v]` matches only
that state.

## Moving a world

A move that would push content out of the vertical range is refused, with counts,
unless you pass `--clip`. `--center` rounds to whole chunks; use `--by` for an exact
offset.

A world with user data is also refused, by `--dry-run` as well. User data is an
opaque blob, so pile cannot find the coordinates in it, and any position your
application stored there would be wrong after the move. Pass `--keep-user-data` to
copy it unchanged, then correct the positions yourself.

## Editing metadata

`pile edit` checks the JSON before it opens the world, so a refused edit writes
nothing. If the JSON has a syntax error, your text is kept in a temporary file and
the path is printed. User data that is not JSON is shown as base64. User data you
do not change is written back byte for byte.

Every dimension file has its own copy of the settings and user data, so that a
single file is complete. Pile reads the overworld's copy. `pile edit` rewrites all
of them together, and `pile verify` warns when they differ.

## Worlds that hold several builds

Some exported worlds hold separate builds far apart, and are too large to draw as
one image. `pile render` then lists each build with the flag that draws it:

```
world too large to render (4240x20752 blocks)
its content sits in 5 separate places; render one with --bounds:
  --bounds 256,-640,655,-209              563 chunks  (400x432 px)
  --bounds 3872,2864,4127,3119            211 chunks  (256x256 px)
  ...
```

```sh
pile render --bounds 256,-640,655,-209 -o map.png world
```

`pile prune --bounds` takes the same box, to keep only that build.

## Empty chunks

Bedrock stores a chunk for every place that was ever loaded, even in a void world,
and `pile convert` keeps them. A stored empty chunk means "this is void"; a missing
chunk makes the server generate one. Empty chunks take almost no disk space, but
each one uses memory while the world is loaded.

```sh
pile prune --empty --dry-run world
pile prune --empty world
```

A chunk is kept if it holds a block, a block entity, an entity, a scheduled update
or user data.
