# pile

This program converts, inspects, edits and compares pile worlds and structures.

```
go install github.com/oriumgames/pile/cmd/pile@latest
```

`pile help` lists all commands, and `pile <command> --help` shows the arguments of
one. A world is a file such as `maps/lobby.pile`. Dimensions are `overworld`,
`nether`, `end`, or the name of a custom one such as `my:dimension`.

Commands that change a world refuse one that a server has open. A command that fails
leaves the file as it was.

| status | meaning |
|--------|---------|
| 0 | It worked. |
| 1 | It failed, or the answer is no: `diff`, `hash`, `check` and `verify` found something. |
| 2 | The command line makes no sense. |

`--max-decoded 256MiB` makes any command refuse files that need more memory than
that. Use it for files from people you do not trust.

## Convert

| command | |
|---------|---|
| `pile convert <from> <to>` | Convert a leveldb world to pile, or a pile world to leveldb. |
| `pile upgrade <world\|structure> [new file]` | Convert a world or structure of pile version 2. |

`pile upgrade maps/lobby` makes `maps/lobby.pile` from the directory `maps/lobby`,
with its dimensions and snapshots, and compares every chunk with the original. The
directory stays until you delete it. For a dimension stored as `dim1000.pile`, say
what it is called: `--dim 1000=my:dimension`. `--recover` accepts a damaged file and
takes the state before the damage.

If something of a leveldb world cannot be read, `pile convert` says what is missing. It
then ends with status 1, also if it made the new world.

Leveldb worlds have no place for markers and user data, so these are lost in that
direction. Custom blocks need no preparation in either.

## Look

| command | |
|---------|---|
| `pile inspect <file>` | Print the settings, sizes and markers. |
| `pile verify <file>` | Read everything and report damage. |
| `pile stats <file>` | Count chunks, entities and more. |
| `pile blocks [--custom] [--quiet] <file\|leveldb world>` | List the blocks used, with the values of their properties. |
| `pile check [--allow ns,ns] <file>` | List blocks that this version does not know, except those of some namespaces. |
| `pile hash [--quiet] <file>...` | Print a number that is equal for equal content. |
| `pile diff <old world> <new world>` | List changed chunks, settings and markers. |
| `pile render [-o map.png] <world>` | Draw a map as PNG. |

`hash` and `diff` compare what is in a world, not how the file was saved. `hash`
ignores the time and weather.

`render` draws the highest block of every column and the markers on top. Boxes
become outlines, positions become crosses, and positions in a list are joined to a
path. It prints the color of each name. `--dim` selects a dimension, `--bounds
x1,z1,x2,z2` a part, `--bg #rrggbb` fills empty places, and `--no-markers` leaves
the markers out.

## Change

`edit`, `move`, `replace`, `prune` and `apply` keep the world as it was as a snapshot,
such as `pre-edit`. `--no-backup` prevents that. With `--dry-run`, `move`, `replace` and
`prune` only tell what would happen.

| command | |
|---------|---|
| `pile edit <world>` | Edit settings, markers and user data as text. |
| `pile move (--by x,y,z \| --spawn-to x,y,z \| --center) <world>` | Move everything in a world. |
| `pile replace (--from block \| --unknown) [--to block] <world>` | Replace blocks everywhere, by air if you do not say what to put there. |
| `pile prune (--bounds x1,z1,x2,z2 \| --empty) <world>` | Delete chunks outside of an area, or empty ones. |
| `pile compact <world>` | Write the file anew, as small as possible. |
| `pile repair <damaged file> <new file>` | Save what can still be read. |

### edit

`edit` opens `$VISUAL` or `$EDITOR`. `--print` prints the text instead, and `--apply
file.json` takes it from a file. Values of markers that JSON does not have look
like this:

| text | |
|------|---|
| `{"$pos": [0.5, 64, 0.5]}` | position |
| `{"$block": [1, 2, 3]}` | position of a block |
| `{"$box": [[1, 2, 3], [4, 5, 6]]}` | area, both corners included |
| `{"$facing": [90, 0]}` | yaw and pitch |
| `{"$vector": [0, 1, 0]}` | direction |
| `{"$bytes": "AAEC"}` | bytes in base64 |
| `{"$uint": 5}` | whole number that is never negative |

A number with a point, such as `2.0`, is a fraction. Any other is a whole number.

### move

`move` takes markers, entities and the spawn along. It cannot see positions in user
data, so it refuses a world that has some unless you add `--keep-user-data`. It also
refuses to cut off blocks at the top and bottom unless you add `--clip`. Offsets of
whole chunks, which are multiples of 16 along X and Z and 0 along Y, are much
faster than others.

### replace

Write properties in brackets: `--to 'minecraft:oak_log[pillar_axis=y]'`. A block to
replace matches with any value of the properties you leave out.

## Structures

| command | |
|---------|---|
| `pile extract --min x,y,z --max x,y,z <world> <structure>` | Cut a structure out of a world, with entities and markers. |
| `pile paste --at x,y,z <structure> <world>` | Put a structure into a world. |
| `pile origin (--set x,y,z \| --zero \| --center) <structure>` | Set the point that a structure is pasted by. `--set` takes the offset from there to its lowest corner. |

`--dim` selects a dimension. With `--skip-air`, air in the structure leaves what is
already there.

## Snapshots

| command | |
|---------|---|
| `pile snapshot <world> <name>` | Keep a copy of a world. |
| `pile snapshots <world>` | List the copies. |
| `pile rollback <world> <name>` | Bring a copy back. The state before becomes `pre-rollback`. If the world is too damaged to open, its file is kept with `.damaged` at the end. |
| `pile unsnapshot <world> <name>` | Delete a copy. |

## Share

| command | |
|---------|---|
| `pile patch -o <patch> <old world> <new world>` | Write the difference of two worlds to a file. |
| `pile apply [--force] <world> <patch>` | Bring a world up to date with it. |
| `pile export <world> <directory>` | Turn one dimension into `structure.pile` and `data.json`. |
| `pile import <directory> <world>` | Make a world from that. |

`export` leaves out biomes, scheduled updates and the user data of chunks, and says so.

`apply` refuses a world that is not the one the patch was made from, unless you add
`--force`, and checks the result.

`pile version` prints versions. Please add them to bug reports.
