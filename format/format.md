# Pile File Format, Version 3

A pile file stores one Minecraft: Bedrock Edition world with all its dimensions, or
one structure, which is a box of blocks cut out of a world. This document describes
every byte of it. You can write a reader and a writer in any language from this
document alone. Two published standards are assumed: Zstandard (RFC 8878) and
xxHash64.

[testdata](testdata) holds example files with their content as JSON, and broken files
that a reader must refuse. [testdata/readme.md](testdata/readme.md) explains them.

## Overview

A file is a header followed by *frames*. Every frame has a checksum. There are four
types:

| frame | content |
|-------|---------|
| group | Up to 128 neighbouring chunks of one dimension. |
| world data | Settings, time, user data and markers. |
| chunk list | Where the groups are, and which chunks to read from each. |
| end record | Where the chunk list and the world data are. The last frame of every save. |

```
new file               the same file after another save

+----------------+     +----------------+
| header         |     | header         |
+----------------+     +----------------+
| group          |     | group          |
| group          |     | group          |
| group          |     | group          |
| chunk list     |     | chunk list     |  no longer used
| world data     |     | world data     |  no longer used
| end record     |     | end record     |  no longer used
+----------------+     +----------------+
                       | group          |  only chunks that changed
                       | chunk list     |  names groups of both saves
                       | world data     |
                       | end record     |
                       +----------------+
```

A save either replaces the file with a new one or adds frames at its end. It never
changes bytes that are already there, so a save that breaks off leaves the one before
it intact.

To read a file:

1. Check the header (§2.1).
2. Read the end record in the last 40 bytes (§2.4). It gives the offset of the world
   data and the chunk list.
3. Read the chunk list (§3). Without one, the file has a single group at offset 8.
4. Read the groups that hold the chunks you want (§4).

**Terms**

| term | meaning |
|------|---------|
| chunk | 16×16 blocks over the full height of its dimension. Chunk (x, z) covers block X `16*x` to `16*x + 15`, and the same for Z. |
| section | 16×16×16 blocks of a chunk. Section `s` covers block Y `16*s` to `16*s + 15`. |
| layer | One block per position of a chunk. Layer 0 holds the block, layer 1 the water in it. Higher ones are possible. |
| block state | The name of a block with its properties, such as the direction of stairs. |
| air | The block state `minecraft:air` without properties, whatever its version. |
| palette | A list. Other data refers to its entries by index, starting at 0. |

**Rules.** *Must* marks a rule. A reader refuses data that breaks one, unless the rule
says that only writers follow it. Limits are part of the rules and are listed in §7. A
field that runs past the end of the data is always an error, and so is data left over
at the end of a body or of one of its parts (§1.2).

Some broken rules may mean that a later version of pile wrote the file. A reader should
say so for a higher version or kind in the header, for byte 7 of the header, and for a
required part that it does not know. Everything else is damage.

A broken rule in a group affects only the chunks of that group. The rest of the file
can be used.

## 1. Basic types

Fixed-size integers are little-endian. Signed ones use two's complement.

| type | encoding |
|------|----------|
| `u8`, `u16`, `u32`, `u64`, `i32` | 1, 2, 4, 8 and 4 bytes. |
| `f64` | IEEE 754 double, 8 bytes little-endian. |
| `uvarint` | Unsigned LEB128 of a 64-bit number: 7 bits per byte, lowest first. The high bit is set on every byte but the last. |
| `svarint` | A signed 64-bit number `v` stored as `uvarint((v << 1) ^ (v >> 63))`, where `>>` copies the sign. 0, -1, 1, -2 become 0, 1, 2, 3. |
| `string` | `uvarint` length in bytes, then UTF-8. |
| `blob` | `uvarint` length in bytes, then the bytes. |
| `bitset(n)` | `ceil(n / 8)` bytes. Bit `i` is bit `i % 8` of byte `i / 8`, where bit 0 is the lowest. |

- A `uvarint` or `svarint` must use as few bytes as possible.
- A `string` must be valid UTF-8.
- Unused bits of a bitset must be 0.
- An `f64` must not be infinite or NaN.

`T[n]` is `n` values of type `T` in a row. Strings are ordered by comparing their bytes
as unsigned numbers. A string that starts another one comes before it.

### 1.1 Chunk order

Chunks are ordered by a number that interleaves the bits of their coordinates, which
keeps neighbours close to each other:

```
order(x, z) = spread(u32(x) xor 0x80000000) | spread(u32(z) xor 0x80000000) << 1
```

`spread` moves bit `i` to bit `2*i` of a 64-bit number. Chunk (0,0) is followed by
(1,0), (0,1), (1,1), (2,0).

### 1.2 Parts

The world data and a piece of every group consist of *parts* like this:

```
uvarint    type * 2 + required
uvarint    length of the content in bytes
           content
```

The types must be ascending, so each occurs at most once, and the first is at least 1.
A writer leaves out a part that says nothing, such as counts that are all 0. A reader
accepts it. The length of the content has no limit of its own.

Later versions of pile may add types without changing the version of the format. A
reader that meets a type it does not know refuses the data if `required` is 1. If it is
0, the part can be ignored. For the types in this document `required` must be 0.

A program that changes a file should keep unknown parts of the world data. It drops
those of a group when it writes the chunks of that group again.

### 1.3 NBT

Entities and block entities are stored as little-endian NBT, as Bedrock stores them on
disk. A value is one compound with an empty name: `u8` 10, `u16` 0, then its fields.

| tag | id | content |
|-----|----|---------|
| End | 0 | Nothing. Ends a compound. |
| Byte, Short, Int, Long | 1, 2, 3, 4 | An integer of 1, 2, 4 or 8 bytes. |
| Float, Double | 5, 6 | IEEE 754, 4 or 8 bytes. |
| Byte_Array | 7 | `i32` count, then bytes. |
| String | 8 | `u16` length in bytes, then the bytes. |
| List | 9 | `u8` tag of the elements, `i32` count, then the elements without tags. |
| Compound | 10 | Fields: `u8` tag, `u16` length of the name, name, content. Then `u8` 0. |
| Int_Array | 11 | `i32` count, then 4-byte integers. |
| Long_Array | 12 | `i32` count, then 8-byte integers. |

- Nothing must follow the root compound.
- The names in a compound must be ascending, compared as in §1, so none occurs twice.
- Names and strings must be at most 32,767 bytes long. They should be UTF-8, but Bedrock
  does not promise it, so a reader keeps their bytes as they are.
- An empty list must have element tag 0, and no other list may have it.

A reader may check these rules only when it needs the value. A writer must keep the tag
of every value. In particular, a List of Int and an Int_Array are different.

## 2. File

### 2.1 Header

| offset | type | field |
|--------|------|-------|
| 0 | 4 bytes | `PILE` in ASCII |
| 4 | `u16` | version: 3 |
| 6 | `u8` | kind: 0 for a world, 1 for a structure |
| 7 | `u8` | 0 |

A reader must refuse any other value.

### 2.2 Frames

| offset | type | field |
|--------|------|-------|
| 0 | 2 bytes | `AB 50` in hexadecimal |
| 2 | `u8` | type: 1 group, 2 world data, 3 chunk list, 4 end record |
| 3 | `u8` | 1 if the content is compressed, else 0 |
| 4 | `u32` | length of the content in the file |
| 8 | `u64` | checksum: xxHash64 with seed 0 of the first 8 bytes of the frame and the content |
| 16 | | content |

Any other value of the first four bytes must be refused.

Compressed content is one or more Zstandard frames in a row. The *body* is what they
decompress to, one after the other. Each must state its content size and use no
dictionary. Its window (RFC 8878, §3.1.1.1.2) must be at most 8 MiB, so one with the
`Single_Segment_flag` set must not hold more than that. Skippable frames are not allowed.
Content that is not compressed is the body itself.

### 2.3 Offsets

Offsets count from the start of the file. The offset of a frame is that of its first
byte.

### 2.4 End record

The body of an end record is 24 bytes long and never compressed:

| offset | type | field |
|--------|------|-------|
| 0 | `u64` | offset of this end record |
| 8 | `u64` | offset of the chunk list, or 0 |
| 16 | `u64` | offset of the world data |

Both frames must lie before the end record. If the offset of the chunk list is 0, there
is exactly one group, it starts at offset 8, and all chunks in it are used. A file
without chunks has a chunk list with 0 groups.

An end record is *valid* if its frame is not broken, its body has 24 bytes, and the
offsets in it are possible: the first is where it is, the others are lower. The end
record of the newest save is the last 40 bytes of the file.

If those are not a valid end record, a save may have broken off. A reader then searches
backwards for the last valid one, uses it, and ignores what follows it. Before that it
must make sure that the save did not finish and was damaged later, because ignoring such
a save would silently lose changes. All of a save but the end record is on disk before
the end record is written, so the save was finished if all of this is true:

- After the valid end record there is at least one frame, and the frames there, each
  found by the length in the one before it, end exactly 40 bytes before the end of the
  file.
- If a multiple of 512, the size of a disk sector, lies inside those 40 bytes, then
  neither the bytes before it nor those after it are all 0. If none does, the 40 bytes
  are not all 0.
- Of the 16 bytes that an end record at this place must have at 0 to 7 and at 16 to 23,
  at least 12 are right, and of those that must not be 0, more than half.

A reader refuses such a file. It also refuses one whose newest valid end record names a
chunk list or world data that is broken. A program that repairs files can use earlier
saves.

### 2.5 Saving

A writer that adds a save must do this in order, so that a crash at any moment leaves a
file that opens:

1. Open the file as §2.4 describes, and stop if that refuses it. Cut off what follows the
   newest valid end record, if anything.
2. Add the groups, the chunk list and the world data. If no chunk changed, the new end
   record may point to the chunk list that is already there.
3. Wait until all of it is on disk.
4. Add the end record and wait again.

A new file is written under another name and then renamed.

## 3. Chunk list

`groupN` is the number of groups, which may be 0, and `cellN` the sum of the cell counts.

| type | field |
|------|-------|
| `uvarint` | number of dimensions |
| `string[]` | names of the dimensions |
| `uvarint` | `groupN` |
| `uvarint[groupN]` | gap: bytes between the end of the previous group and the start of this one. For the first, between offset 8 and its start. |
| `uvarint[groupN]` | length of the content of the group's frame |
| `uvarint[groupN]` | index of the group's dimension |
| `uvarint[groupN]` | number of cells of the group, 1 to 128 |
| `uvarint[groupN]` | number of chunks in the group |
| `(svarint, svarint)[cellN]` | X and Z of the cells |
| `u64[cellN]` | masks of the cells |

A cell is an area of 8×8 chunks. The cell at (x, z) covers chunks `8*x` to `8*x + 7` and
`8*z` to `8*z + 7`. Bit `(z & 7) * 8 + (x & 7)` of its mask is set if chunk (x, z) is
read from the group. The coordinates of a cell are stored as the difference to the cell
before it, also across groups. The first one is stored as it is.

- Groups are in the order of the file. They must end before the end record.
- The name of the overworld is written as the empty string and must not be written as
  `overworld`. In a structure all groups are in one dimension, whose name is empty.
- Names must be different, in the order of the first group that uses them, and all used.
- The cells of a group must be ascending in the order of §1.1. No mask may be 0.
- Within a dimension, a chunk must be read from only one group.

A reader must refuse a group that has another length, dimension or number of chunks than
the list says, or that does not have a chunk that the list reads from it.

A group may hold more chunks than are read from it. The others are older copies of
chunks that a later group replaced, or deleted chunks. A reader must ignore them, but
they must follow the rules too, because the group is decoded as a whole.

## 4. Groups

All chunks of a group belong to one dimension and have the same height. `chunkN` is the
number of chunks, and `sectionN` the number of sections of each.

| type | field |
|------|-------|
| `i32` | block version (§4.1), not 0 |
| `string` | name of the dimension, empty for the overworld and in structures. `overworld` is not allowed. |
| `svarint` | lowest section |
| `uvarint` | `sectionN` |
| `uvarint` | `chunkN` |
| `(svarint, svarint)[chunkN]` | X and Z of the chunks, each as the difference to the chunk before. The first one is stored as it is. |
| | block palette (§4.1) |
| | biome palette (§4.2) |
| | for each chunk: its storages (§4.3) |
| | biomes (§4.4) |
| | parts (§4.5) |
| | blocks (§4.3) |

Chunks must be ascending in the order of §1.1. Groups of one dimension may differ in
height, if the server changed it.

In a structure, the lowest section must be 0 and coordinates must not be negative. All
positions in it, also those in entities, count from its lowest corner.

A dimension has a name such as `nether`, `end` or `my:dimension`, and it should be the
one that the server registers it under.

Which chunks go in which group is up to the writer. Fewer and larger groups are smaller
in total, but loading a chunk reads its whole group. This is what pile does: a
dimension of up to 512 chunks is split evenly into as few groups as possible, and a
larger one into groups of about 64 chunks, keeping cells together.

### 4.1 Block palette

| type | field |
|------|-------|
| `uvarint` | number of block states |
| | for each: `string` name, `uvarint` number of properties, the properties |
| `uvarint` | number of states with a version of their own |
| | for each: `uvarint` index, as the difference to the one before, `i32` version |

A property is a `string` name, a `u8` type and a value:

| type | value |
|------|-------|
| 0 | `u8` |
| 1 | `i32` |
| 2 | `string` |

The names of properties must be ascending. The index of the first state with a version
of its own is stored as it is, and later differences must not be 0. Such a version must
not be 0 or equal to that of the group. The palette must not hold a state with the same
version twice.

A *block version* is the Minecraft version that a state was written for, as Bedrock
numbers them: four bytes, the highest being the major version. 1.21.60.33 is
`0x01153C21`. A state without its own has the version of the group. If it is older than
the version of the server, the server updates the state as the game does. If the server
does not know a state, it must keep it as it is, with its version, and show something
else in its place.

In a structure, one entry may have an empty name, no properties and no version of its
own. Everywhere else an empty name is an error. This entry means *nothing*:
pasting the structure leaves what is already at that position. It may only be used on
layer 0, and other layers of such a position mean nothing either.

### 4.2 Biome palette

| type | field |
|------|-------|
| `uvarint` | number of biomes, at most 254 |
| `string[]` | names |

A name must include a colon, as in `minecraft:plains`, and must occur only once.
Without biomes in the palette, all chunks are plains. If there is one, it fills all
chunks. A structure must not have biomes. The name `unknown:` followed by a decimal
number stands for a biome of which the writer knew only the number. Anything else after
it is a name like any other.

### 4.3 Blocks

A *storage* is one section on one layer. Only storages that hold anything but air are in
the file:

| type | field |
|------|-------|
| `uvarint` | number of layers of the chunk |
| `bitset(sectionN)[]` | for each layer: the sections that are stored, the lowest section being bit 0 |

The highest layer must have at least one section. Everything not stored is air. A writer
must not store a section of air. A structure must not leave out sections of *nothing*.

The blocks of all storages are the last bytes of the body. Let `T` be the number of
storages of all chunks together. The blocks are `T * 4096` bytes with the lower 8 bits
of the palette indices. If the block palette has more than 256 entries, as many bytes
with the upper 8 bits follow. Both parts have this order:

```
for each chunk
  for x = 0 to 15
    for z = 0 to 15
      for each storage of the chunk, by layer and then by section
        for y = 0 to 15
          one byte
```

So the blocks of a column of a chunk are next to each other. The start of this data
follows from its size and the end of the body. It must not overlap what comes before.
Every index must be in the palette.

A structure can be smaller than its chunks. A reader ignores blocks, block entities and
entities outside of its size. They must follow the rules anyway.

### 4.4 Biomes

This part exists only if the biome palette has at least two entries.

| type | field |
|------|-------|
| `u8[chunkN * sectionN]` | a tag for every section of every chunk, from the lowest section |
| `u8[4096][]` | data for every section with tag 255, in the same order |

| tag | meaning |
|-----|---------|
| 0 to 253 | The section has this biome of the palette everywhere. |
| 254 | The section has the same biomes as the one below it. Not allowed in the lowest section. |
| 255 | The section has data: an index of the palette for every position. Position (x, y, z) in the section is byte `x * 256 + z * 16 + y`. |

Tags and indices must be in the palette.

### 4.5 Parts of a group

The parts (§1.2) end where the blocks begin.

| type | content |
|------|---------|
| 1 | block entities |
| 2 | entities |
| 3 | scheduled updates, not in structures |
| 4 | clocks, not in structures |
| 5 | user data |
| 6 | legacy states, not in structures |

Values of the same kind are stored together, for all chunks, in the order of the
chunks. The *position* of an entry is a `u8` holding `x | z << 4`, with x and z from 0
to 15, and the `svarint` Y of the block. Y must be inside the chunk.

**Block entities**, such as chests:

| type | field |
|------|-------|
| `uvarint[chunkN]` | number of entries of each chunk |
| position`[]` | for each entry |
| `uvarint[]` | for each entry: length of its NBT |
| | for each entry: its NBT |

The entries of a chunk must be ascending by Y, then Z, then X. So there is at most one
at a position. Writers leave the fields `x`, `y` and `z` out of the NBT, because the
position says it already. Readers add them as Int, replacing any that are there.

**Entities**:

| type | field |
|------|-------|
| `uvarint[chunkN]` | number of entities of each chunk |
| `u64[]` | for each entity: its unique ID, in two's complement |
| `uvarint[]` | for each entity: length of its NBT |
| | for each entity: its NBT |

The IDs of a chunk must not descend, compared as signed numbers. They may repeat. Writers
leave the field `UniqueID` out of the NBT, and readers add it as Long, replacing any that
is there.

**Scheduled updates** are blocks that will do something at a certain time, such as
flowing water:

| type | field |
|------|-------|
| `uvarint[chunkN]` | number of updates of each chunk |
| | for each update: position, `uvarint` index of a block state, `svarint` ticks from the clock of the chunk |

A chunk must not hold an update twice. Several may be at one position.

**Clocks**: `svarint[chunkN]`, the time in ticks at which each chunk was saved. It is 0
if the part is left out.

**User data**: `uvarint[chunkN]` with the length of the data of each chunk, then the data.
Its meaning is up to the program that uses the world.

**Legacy states**: `bitset(chunkN)`. A set bit marks a chunk converted from an older
version of the game whose blocks have not been matched to their neighbours yet, such as
fences that are not connected. The server does that when it loads the chunk.

## 5. World data

The body consists of parts (§1.2):

| type | content | |
|------|---------|---|
| 1 | settings | in every world, not in structures |
| 2 | clock | not in structures |
| 3 | user data | |
| 4 | markers | |
| 5 | size | in every structure, not in worlds |

**Settings**

| type | field |
|------|-------|
| `string` | name of the world |
| `svarint[3]` | spawn: X, Y, Z of a block. Each must fit in an `i32`. |
| `u8` | bit 0: time passes. bit 1: weather changes. Others must be 0. |
| `svarint` | ticks that players must sleep to skip the night |
| `svarint` | game mode: 0 survival, 1 creative, 2 adventure, 3 spectator |
| `svarint` | difficulty: 0 peaceful, 1 easy, 2 normal, 3 hard |
| `svarint` | distance in chunks up to which chunks are ticked |

The last three must fit in an `i32`. A server may define more game modes and
difficulties.

**Clock**. Everything in it is 0 if the part is left out.

| type | field |
|------|-------|
| `svarint` | time of day in ticks |
| `svarint` | ticks since the world was made |
| `svarint` | ticks until rain starts or stops |
| `svarint` | ticks until thunder starts or stops |
| `u8` | bit 0: it rains. bit 1: it thunders. Others must be 0. |

**User data** is the whole content. Its meaning is up to the program that uses the world.

**Size**

| type | field |
|------|-------|
| `uvarint[3]` | size in blocks along X, Y and Z, at least 1 each |
| `svarint[3]` | offset from the position the structure is pasted at to its lowest corner |

The chunks of a structure must have `ceil(sizeY / 16)` sections and start inside of the
size. Chunk (0, 0) holds the lowest corner. Chunks that are left out are air.

## 6. Markers

A marker gives a name to a place, or to anything else that a program wants to find in a
world: a spawn point, an area, a camera path.

| type | field |
|------|-------|
| `uvarint` | number of markers |
| | for each: `string` name, `string` dimension, value |

The dimension is empty for the overworld and in structures. `overworld` is not allowed.
Names may repeat, and the order counts. A value starts with a `u8` type:

| type | value | content |
|------|-------|---------|
| 0 | null | |
| 1 | false | |
| 2 | true | |
| 3 | integer | `svarint` |
| 4 | unsigned integer | `uvarint` |
| 5 | number | `f64` |
| 6 | text | `string` |
| 7 | bytes | `blob` |
| 8 | list | `uvarint` count, then values |
| 9 | map | `uvarint` count, then for each: `string` key, value. Keys must be ascending. |
| 16 | position | `f64[3]`: X, Y, Z |
| 17 | block | `svarint[3]`: X, Y, Z |
| 18 | box | block, block: the lowest and the highest corner, both included |
| 19 | facing | `f64[2]`: yaw and pitch in degrees |
| 20 | vector | `f64[3]`: X, Y, Z |

No coordinate of the first corner of a box may be greater than that of the second. In a
structure, positions count from its lowest corner.

Types 16 to 20 say how a value changes when the blocks do. A program that moves a world
by (dx, dy, dz) adds that to positions, blocks and boxes. Facings and vectors stay. A
program that turns a structure a quarter clockwise, seen from above, changes them as
follows, where `n` is the size along Z before:

| value | becomes |
|-------|---------|
| position (x, y, z) | (n - z, y, x) |
| block (x, y, z) | (n - 1 - z, y, x) |
| box | both corners turned as blocks, then put in order again |
| facing (yaw, pitch) | (yaw + 90, pitch) |
| vector (x, y, z) | (-z, y, x) |

A yaw may be stored with any multiple of 360 added.

## 7. Limits

A reader must refuse a file beyond these limits, and may refuse one that takes more
memory than it is willing to use.

| what | limit |
|------|-------|
| body of a group | 256 MiB |
| body of the world data | 64 MiB |
| body of the chunk list | 256 MiB |
| chunks in a group | 1 to 128 |
| sections | -2048 to 2047, at least one per chunk |
| layers of a chunk | 255 |
| block palette of a group | 65,536 states |
| properties of a block state | 64 |
| biome palette of a group | 254 biomes |
| block entities, entities and updates of a chunk | 1,048,576 each |
| `string` | 65,535 bytes |
| `blob`, NBT of one entry, user data of the world, user data of a chunk | 16 MiB |
| NBT | 1,048,576 lists and compounds inside the root. Values up to level 64: the fields of the root are level 1, and what is inside a list or compound is one level deeper than it. |
| chunks that a file lists | 67,108,864 |
| dimensions in a file | 65,536 |
| cells of a group | 128 |
| X and Z of a chunk | an `i32` |
| structure | 1,048,576 blocks along X and Z, 32,768 along Y. Offset up to 2^30 in each direction. |
| markers | 1,048,576, with 4,194,304 values in total, lists and maps included. Values up to level 64: that of the marker is level 0. |
| block coordinates in markers | 2^40 in each direction |
| type of a part of the world data | 1,048,576 |

## 8. Equal files

Pile writes the same bytes for the same content, as long as the file is written anew and
the same version of pile compresses it. Bodies are equal between all writers that follow
these conventions. Readers must not rely on them.

- Groups are split as described in §4. One that would hold chunks of different heights,
  more than 16 MiB of blocks, biomes and other data, or too many block states or biomes
  is split further. The overworld comes first and the other dimensions follow by name.
- The block palette holds only states that are used. It is ordered by the number of
  positions with the state, most first, then by the encoded name and properties, then by
  the version. States that only scheduled updates use come last.
- The biome palette holds only biomes that are used. It is ordered by the number of
  sections that have only that biome, most first, then by name. Chunks without biomes do
  not count. A section with one biome everywhere has no data, and tag 254 is
  used only for a section that would need data. If all chunks are plains everywhere, the
  palette is empty.
- Updates are ordered by Y, Z, X, tick and state.
- NBT fields and map keys are ordered by name, as everywhere.
