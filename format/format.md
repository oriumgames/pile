# Pile File Format, Version 2

A pile file stores the chunks of one Minecraft: Bedrock Edition dimension, or one
structure. This document describes every byte of it. You can write a reader and a
writer in any language from this document alone. Two published standards are
assumed: Zstandard (RFC 8878) and xxHash64.

[vectors.md](vectors.md) describes test files: valid ones with their expected
content, and invalid ones that a reader must refuse.

## Overview

There are three kinds of file. All start with the same 16-byte header and end with
the same 44-byte footer.

| file | kind, mode | body |
|------|------------|------|
| solid world | 0, 0 | One unit, usually compressed. It is rewritten in full on every save. Equal content gives equal bytes before compression. |
| indexed world | 0, 1 | Many independent frames. Saves append to the file, and single chunks can be read alone. |
| structure | 1, 0 | One unit, like a solid world, holding a free-standing box of blocks. |

```
solid world                         indexed world

+-----------------------+           +-----------------------+
| header                |           | header                |
+-----------------------+           +-----------------------+
| body:                 |           | frame: chunk record   |
|   metadata            |           | frame: chunk record   |
|   block palette       |           | frame: palette segment|
|   biome palette       |           | frame: metadata       |
|   section blob table  |           | frame: directory      |--+
|   chunk records       |           | footer                |  | older
+-----------------------+           +-----------------------+  | checkpoint
| footer                |           | frame: chunk record   |  |
+-----------------------+           | frame: directory      |--+ newest
                                    | footer                |    checkpoint
                                    +-----------------------+
```

**Terms**

| term | meaning |
|------|---------|
| column, chunk | A 16×16 area of blocks over the full height of the world. |
| section | A 16×16×16 cube of a column. Section `s` covers block Y `16*s` to `16*s + 15`. |
| cell | A 16×16×16 cube of a structure. |
| layer | One set of 4096 blocks in a section. Layer 0 is the block. Layer 1 is the liquid of a waterlogged block. |
| global palette | The list of all block states, or all biomes, that a file uses. |
| section blob | One encoded layer, or the encoded biomes of one section. It has a local palette of references into a global palette. |
| frame | A byte range of an indexed file that holds one item. |
| checkpoint | A directory frame and its footer. Together they describe the whole state of an indexed file. |

**Rules.** Capitalised key words have the meaning RFC 2119 gives them. Layouts are
binding too. A MUST about the content of a file is marked with who upholds it:

- `[R]` A reader refuses a file that breaks the rule. The file is *invalid*.
- `[W]` A writer upholds the rule, and a reader does not check it. Often it could not,
  because the file holds no evidence.

In an indexed world, a broken `[R]` rule in a directory, or in a frame it needs, makes that
checkpoint unusable, and an older one may still open (§5.6). A broken rule inside one
chunk record is an error for that chunk only.

A rule without a mark is about the behaviour of a reader or a writer, not about a file.

A field that runs past the end of its container is always an error. So is a value
outside the range that a layout gives, such as `layerN` 0.

---

## 1. Primitives

### 1.1 Numbers, strings and blobs

Fixed-width integers are little-endian. Signed ones use two's complement.

| type | encoding |
|------|----------|
| `u8`, `u16`, `u32`, `u64`, `i32` | Fixed width: 1, 2, 4, 8 and 4 bytes. |
| `uvarint` | Unsigned LEB128 of a 64-bit value: 7 bits per byte, low bits first. The high bit is set on every byte but the last. |
| `svarint` | A signed 64-bit value `v`, stored as `uvarint((v << 1) ^ (v >> 63))` with an arithmetic right shift. 0, -1, 1, -2 become 0, 1, 2, 3. |
| `string` | `uvarint` byte length, then that many bytes of UTF-8. |
| `blob` | `uvarint` byte length, then that many bytes. |
| `bitset(n)` | `ceil(n / 8)` bytes. Bit `i` is bit `i % 8` of byte `i / 8`, where bit 0 is the lowest. |

1. `[R]` A `uvarint` or `svarint` MUST use the fewest bytes that hold its value, and
   the value MUST fit in 64 bits.
2. `[R]` A `string` MUST be at most 65,535 bytes long and MUST be valid UTF-8.
3. `[R]` A `blob` MUST be at most 16,777,216 bytes long.
4. `[R]` The unused high bits in the last byte of a bitset MUST be zero.

*Bytewise order* means comparing byte strings as unsigned bytes from the start. If
one string is a prefix of the other, the shorter one comes first.

### 1.2 Block index

Inside a section or cell, the block at local position (x, y, z), each 0 to 15, has
index

```
i = (x << 8) | (z << 4) | y          0 to 4095
```

### 1.3 Light arrays

A light array holds one 4-bit value per block in 2048 bytes. The value for index `i`
is in byte `i >> 1`: the low four bits when `i` is even, the high four bits when `i`
is odd.

### 1.4 Morton key

Chunks are sorted by a 64-bit key that interleaves the bits of their coordinates.

```
key(x, z) = spread(u32(x) XOR 0x80000000)
          | spread(u32(z) XOR 0x80000000) << 1
```

`u32` reinterprets the 32-bit two's complement value as unsigned. `spread` moves bit
`i` of its input to bit `2*i`. Keys are compared as unsigned integers.

### 1.5 NBT

NBT blobs use the little-endian Bedrock disk encoding. A blob is one compound tag:

```
u8    10              TAG_Compound
u16   0               length of the root name, which is empty
...                   compound payload
```

| tag | id | payload |
|-----|----|---------|
| End | 0 | none; ends a compound |
| Byte, Short, Int, Long | 1, 2, 3, 4 | integer of 1, 2, 4 or 8 bytes |
| Float, Double | 5, 6 | IEEE 754, 4 or 8 bytes |
| Byte_Array | 7 | `i32` count, then bytes |
| String | 8 | `u16` byte length, then bytes |
| List | 9 | `u8` element tag, `i32` count, then the element payloads |
| Compound | 10 | fields, each `u8` tag, `u16` name length, name, payload; then `u8` 0 |
| Int_Array | 11 | `i32` count, then 4-byte integers |
| Long_Array | 12 | `i32` count, then 8-byte integers |

1. `[R]` The root MUST be a compound with an empty name, and the blob MUST end with it.
2. `[R]` The names in a compound MUST be unique and in ascending bytewise order.
3. `[R]` A name or a string value MUST be at most 32,767 bytes long, because Bedrock
   readers take the length as a signed 16-bit number.
4. `[R]` An empty list MUST have element tag 0, and a list with elements MUST NOT.
5. `[R]` Counts MUST NOT be negative, and every tag MUST be one of those listed above.
6. `[R]` Nesting depth and container count MUST stay within the limits of §8.1.
7. `[W]` A writer MUST write each value back with the tag it was read with.

Rule 7 covers lists and arrays in particular. A `List` of ints and an `Int_Array` hold
the same numbers but are different content, and Bedrock uses both.

NBT strings are plain bytes here. A reader does not check that they are UTF-8.

User data (§4.1, §4.3) is not NBT. It is opaque bytes, and the format never looks
inside it.

---

## 2. Header, footer and compression

```
+------------------+
| header, 16 bytes |   never compressed
+------------------+
| body             |   solid world and structure: one unit
|                  |   indexed world: frames
+------------------+
| footer, 44 bytes |   never compressed
+------------------+
```

### 2.1 Header

| offset | type | field | value |
|--------|------|-------|-------|
| 0 | 4 bytes | magic | `PILE`, bytes 50 49 4C 45 |
| 4 | `u16` | version | 2 |
| 6 | `u8` | kind | 0 = world, 1 = structure |
| 7 | `u8` | mode | 0 = solid, 1 = indexed |
| 8 | `u32` | flags | §2.3 |
| 12 | `i32` | blockVersion | Minecraft version of the block states, below |

1. `[R]` The magic, the version, the kind and the mode MUST have the values listed.
2. `[R]` A structure MUST be solid: kind 1 with mode 1 does not exist.
3. `[R]` `blockVersion` MUST NOT be zero.

`blockVersion` is the number Bedrock stores with a block state, with one byte each for
major, minor, patch and revision: 1.21.60.33 is `0x01153C21`. A block state is only
meaningful together with it (§9.1).

A reader for version 2 refuses every other version. No field is optional or ignorable,
so a change to the format always gets a new version number.

For an indexed world, only the magic and the version have to be intact. The other fields
are repeated in the directory, and those copies count (§5.5). To choose how to read a file,
use the mode in the header. If that does not work, a `dirOffset` other than zero in the
footer (§2.2) also marks an indexed world.

### 2.2 Footer

The footer is the last 44 bytes of the file.

| offset | type | field | solid world, structure | indexed world |
|--------|------|-------|------------------------|---------------|
| 0 | `u64` | hash | §2.4 | §2.4 |
| 8 | `u64` | dirOffset | 0 | file offset of the directory frame |
| 16 | `u64` | dirLength | 0 | stored length of the directory frame |
| 24 | `u64` | generation | 0 | 1 for the first checkpoint, then one more each time |
| 32 | `u64` | prevFooter | 0 | file offset of the previous footer, or 0 |
| 40 | 4 bytes | magic | `ELIP` | `ELIP`, bytes 45 4C 49 50 |

1. `[R]` In a solid world or a structure, the four fields from offset 8 to 39 MUST be
   zero.

§5.6 gives the rules for the footer of an indexed world.

### 2.3 Flags

| bit | name | meaning |
|-----|------|---------|
| 0 | StoreLight | Chunk records contain light (§4.6). |
| 1 | Stats | The metadata contains statistics (§4.2). |
| 2 | reserved | |
| 3 | DefaultBiome | Bits 16 to 31 name the default biome (§4.7). |
| 4 | Uncompressed | The body, or every frame, is stored without Zstandard. |
| 5 to 15 | reserved | |
| 16 to 31 | defaultBiomeRef | A reference into the biome palette. |

1. `[R]` Reserved bits MUST be zero.
2. `[R]` `defaultBiomeRef` MUST be zero when `DefaultBiome` is clear.
3. `[R]` In a solid world, `StoreLight` MUST be clear when no section has light.
4. `[R]` In an indexed world, `Stats` and `DefaultBiome` MUST be clear.
5. `[R]` In a structure, every flag except `Uncompressed` MUST be clear.

In an indexed world, `StoreLight` is chosen when the file is created and applies to
every record. It may be set while no section has light.

### 2.4 Checkpoint hash

```
hash = xxHash64(header image || payload || footer bytes 8 to 43)
```

- The *header image* is the 16 bytes of §2.1. In an indexed world with a damaged header, it
  is rebuilt from the directory (§5.6).
- The *payload* is the body as stored, compressed or not. For an indexed world it is
  the directory frame as stored.

1. `[R]` The hash in the footer MUST match the file.
2. `[R]` Every xxHash64 in this format MUST use seed 0.

The hash detects damage. It does not detect tampering, since anyone can compute it.

### 2.5 Zstandard

Unless `Uncompressed` is set, a writer stores a solid body as one Zstandard frame, and
each frame of an indexed world as one Zstandard frame. It adds no skippable frames and no
bytes after it.

1. `[R]` The window size of a Zstandard frame MUST NOT exceed 8 MiB.
2. `[R]` The decompressed size MUST stay within the limits of §8, and so MUST the size
   of a body or frame that is stored uncompressed.

A *single-segment* frame has no window field. Its window size is its content size, so
content over 8 MiB cannot use that form.

A frame need not state its content size, and most small ones do not. Count the bytes as
they are produced and stop at the limit. Any compression level or encoder is allowed;
compressed bytes are never compared.

---

## 3. Shared parts

Solid worlds, indexed worlds and structures all use these parts.

### 3.1 Block palette

```
count            uvarint
entry[count]:
  name           string        "minecraft:stone"
  propN          uvarint
  prop[propN]:
    key          string
    type         u8            0, 1 or 2
    value                      type 0: u8     (NBT byte; booleans are 0 or 1)
                               type 1: i32    (NBT int)
                               type 2: string (NBT string)
overrideN        uvarint
override[overrideN]:
  indexDelta     uvarint       the first counts from 0, each later one from the
                               previous overridden index
  version        i32
```

An entry's block version is the *palette version*, unless an override gives it another
one. The palette version is `blockVersion` from the header, or the version at the start
of the segment in an indexed world (§5.3). Overrides exist for block states that a
writer kept without understanding them (§9.1). Most files have none.

1. `[R]` Property keys in an entry MUST be unique and in ascending bytewise order.
2. `[R]` Overridden indices MUST strictly ascend, MUST be below `count`, and the
   running sum MUST NOT wrap past 64 bits.
3. `[R]` An override's version MUST NOT be zero and MUST differ from the palette
   version.
4. `[R]` Two entries with the same name, the same properties and the same block version
   MUST NOT both be present.
5. `[W]` In a solid world or a structure, entries MUST be sorted as described below. The
   palette lists only states that the file uses.

A reader MUST NOT check rule 5, since the counts behind the order are not stored.

**Sort order.** Compare in this sequence:

1. Reference count, highest first.
2. The encoded entry, from the length of `name` to the last property value, in bytewise
   order. The length comes first, so a shorter name sorts before a longer one. Biome names
   (§3.2) compare without their length.
3. Block version, lowest first, as a signed number.

The *reference count* of a state is the number of local palettes (§3.3) that contain it,
plus the number of scheduled updates that name it. For these counts:

- `[W]` Local palettes MUST be counted once for every layer that uses them, before
  equal blobs are merged (§3.4).
- `[W]` Layers and sections that are dropped because they are air (§4.3) MUST NOT be
  counted.

An indexed world does not sort. Entries are in the order they were first needed.

### 3.2 Biome palette

```
count            uvarint
name[count]      string        "minecraft:plains"
```

1. `[R]` Every name MUST contain a colon. A bare `plains` is invalid.
2. `[R]` A name MUST NOT repeat.
3. `[W]` In a solid world, names MUST be sorted by reference count, highest first, then
   by name in bytewise order.

The palette of a solid world lists only names that the file uses. The reference count is the
number of sections whose biomes include the name.
`[W]` Sections MUST be counted before the default biome is left out (§4.7).

### 3.3 Section blob

A section blob stores 4096 values: one block layer, or the biomes of a section.

```
paletteN         uvarint       1 to 65,536
ref[paletteN]    uvarint       references into the global palette
width            u8            bytes per index: 0, 1 or 2
index[4096]      u8 or u16     absent when width is 0
```

`index[i]` selects the entry of `ref` for position `i` (§1.2). With width 0, every
position has the value `ref[0]`; the blob is then called *uniform*.

1. `[R]` References MUST strictly ascend and MUST be inside the global palette.
2. `[R]` `width` MUST be 0 when `paletteN` is 1, 1 when it is 2 to 256, and 2 when it is
   larger.
3. `[R]` Every index MUST be below `paletteN`.
4. `[R]` Every entry of `ref` MUST be used by at least one index.

These rules give each section exactly one encoding. Rule 4 also means that a blob is
uniform exactly when all its values are equal. The rules for air layers (§4.3) and the
default biome (§4.7) rely on that.

### 3.4 Section blob table

Solid worlds and structures store each distinct section blob once and refer to it by
number.

```
count            uvarint
blob[count]      section blobs, one after another
```

A blob reference is a number below `count`. Blobs have no length field; parse one to find
the next. Block and biome blobs share the
table. The place that uses a blob decides which palette its references mean.

1. `[R]` Two blobs in the table MUST NOT have the same bytes.
2. `[R]` Every blob MUST be used at least once.
3. `[R]` Blobs MUST be numbered in the order of first use: reading the file from the
   start, each blob reference is either a number seen before or the next new one, starting
   at 0.

---

## 4. Solid world (kind 0, mode 0)

The body holds, in this order:

```
metadata         §4.1
block palette    §3.1
biome palette    §3.2
blob table       §3.4
chunkN           uvarint
record[chunkN]   §4.3
```

1. `[R]` Records MUST be sorted by strictly ascending Morton key, so that a position
   cannot repeat.
2. `[R]` The body MUST end with the last record.

### 4.1 Metadata

```
settings         blob          NBT compound, §7.1; may be empty (length 0)
userData         blob          opaque application data; may be empty
stats            blob          only when flag Stats is set; NBT compound, §4.2;
                               may be empty
```

`[R]` A settings or stats blob that is not empty MUST be valid NBT (§1.5).

Length 0 and a compound without fields are different content. A writer keeps the one it
was given.

### 4.2 Statistics

| field | tag | meaning |
|-------|-----|---------|
| `chunks` | Long | chunk records |
| `filledSections` | Long | sections with block data |
| `uniqueBlobs` | Long | entries in the blob table |
| `blockStates` | Long | entries in the block palette |
| `biomes` | Long | entries in the biome palette |

1. `[R]` A listed field that is present MUST have the listed tag.
2. A reader MUST accept a compound with fields missing, and MUST ignore fields it does not
   know.

Writers store all five. The numbers are only informative; a reader does not compare them
with the content.

### 4.3 Chunk record

```
dx, dz           svarint × 2   chunk position minus the previous record's;
                               the first record counts from (0, 0)
minSection       svarint       lowest section
sectionN         uvarint       number of sections, at least 1
blockPresence    bitset(sectionN)
for each set bit, ascending:
  layerN         uvarint       1 to 255
  blobRef[layerN]  uvarint     layer 0 first
biomePresence    bitset(sectionN)
for each set bit, ascending:
  blobRef        uvarint
light            §4.6, only when flag StoreLight is set
beN              uvarint
blockEntity[beN] §4.4
entN             uvarint
entity[entN]     blob, §4.5
tick             svarint       the chunk's own tick counter
updateN          uvarint
update[updateN]:               scheduled block updates
  packedXZ       u8            low four bits: x in the chunk; high four bits: z
  y              svarint       block Y in the world
  blockRef       uvarint       reference into the block palette
  at             svarint       tick at which the update runs
userData         blob          opaque application data
```

Bit `i` of a bitset is section `minSection + i`. The world position of a packed x or z is
`16 * chunk coordinate + packed value`.

**Position and height**

1. `[R]` The chunk position MUST fit in 32-bit signed integers; compute the sums in 64
   bits.
2. `[R]` Sections MUST lie between -2048 and 2047, so that every block Y fits in 16 bits.
3. `[R]` The Y of every block entity and scheduled update MUST lie inside the sections
   that the record declares.
4. `[R]` The `blockRef` of an update MUST be inside the block palette.
5. `[W]` A record MUST declare the full height of its dimension, even when sections at the
   top or bottom, or all of them, are empty.

**Sections and layers.** A layer is *air* when its blob is uniform and its one state is
`minecraft:air`, without properties and at any block version. A state that the reader
cannot resolve is never air, even if the reader shows it as air (§9.1).

6. `[R]` The last layer of a present section MUST NOT be air.
7. `[W]` A section whose layers are all air MUST be absent, and air layers above the last
   other layer MUST be dropped.
8. `[W]` An air layer below another layer MUST be stored, because layer numbers have
   meaning: removing layer 0 would turn the water in layer 1 into the block itself.
9. A reader MUST NOT treat a section as absent because its layer 0 is air.

An absent section, and any layer above the last stored one, is air. A chunk with no
sections present is still a chunk: it means "generated, and empty". A chunk without a
record has not been generated.

### 4.4 Block entity

```
packedXZ         u8            as for scheduled updates
y                svarint       block Y in the world
nbt              blob          NBT compound, never length 0
```

A writer removes the fields `x`, `y` and `z` from the compound. A reader adds them back
as Int tags with the world position, and replaces them if they are present with any tag.

### 4.5 Entity

Each entity is one NBT compound, stored whole; the blob never has length 0. In a world,
the format reads only `UniqueID`, a Long. In a structure it reads no field.
Other fields are the application's own; Bedrock uses `identifier` (String) and `Pos` (a
List of three Floats), among others.

`[W]` A writer MUST store `UniqueID` as a Long, and a reader MUST keep its value
unchanged, including zero.

If `UniqueID` is missing or has another tag in a world, the file is still valid. The reader
chooses an id, and stores it when the entity is written again (§9.2 gives the one Go uses).

### 4.6 Light

```
lightPresence    bitset(sectionN)
for each set bit, ascending:
  flags          u8            bit 0: block light follows; bit 1: sky light follows
  blockLight     2048 bytes    only if bit 0 is set; §1.3
  skyLight       2048 bytes    only if bit 1 is set; §1.3
```

1. `[R]` Bits 2 to 7 of `flags` MUST be zero.
2. `[R]` `flags` MUST NOT be zero.

A section can have light and no blocks. Light is a cache, and a reader may skip it and
compute its own.

### 4.7 Default biome

Most sections of a world have one biome. A solid world names the most common one in the
header and leaves those sections out.

- With `DefaultBiome` set, a section absent from `biomePresence` consists of the biome
  `defaultBiomeRef`.
- With `DefaultBiome` clear, an absent section consists of `minecraft:plains`. This
  happens in files written without biomes, whose biome palette is empty.

1. `[R]` With `DefaultBiome` set, `defaultBiomeRef` MUST be inside the biome palette.
2. `[R]` With `DefaultBiome` set, a section that consists only of the default biome MUST
   be absent.
3. `[W]` The default MUST be the biome that is the only biome of the most sections, and
   among equals the one with the lowest palette reference.
4. `[W]` `DefaultBiome` MUST be set when the file has a section with uniform biomes and
   the chosen reference is at most 65,535. It MUST be clear otherwise.
5. An absent section MUST decode by the name `minecraft:plains`, not by a numeric biome
   id, because the ids change between game versions.

A writer may offer to leave biomes out. The file is valid, but it stores less than the chunks
had: read back, every section is `minecraft:plains`. Written again by the rules above, it has a
palette with that name and the flag set.

### 4.8 Order and identity

Every collection has one order:

| collection | order |
|------------|-------|
| chunk records | Morton key |
| block entities | y, then z, then x |
| scheduled updates | y, then z, then x, then `at`, then `blockRef` |
| entities | `UniqueID` as a signed number, then the stored NBT in bytewise order |
| structure block entities | y, then z, then x |
| structure entities | the stored NBT in bytewise order |

The *stored NBT* is the content of the blob, without its length. Since `blockRef` is a
reference into the sorted palette, sort updates after the palette.

1. `[R]` Block entities and scheduled updates MUST be in strictly ascending order, in
   worlds and in structures. No two block entities can share a position, and no two
   updates can share all five values.
2. `[W]` Entities MUST be in the order above. A reader accepts any order.

A solid world or structure that follows every rule in this document has exactly one
uncompressed body for its content.

**Content hash.** To compare the content of two files, use the xxHash64 of the
uncompressed body of the solid form:

- Decode the file, whichever kind it is, and encode it again as an uncompressed solid
  world, or as a structure, by all the rules above.
- Leave out light and statistics.
- Absent biomes are `minecraft:plains`, and are encoded as such (§4.7).
- Upgrade known block states to the version being written. Merge entries that become equal.
- Hash the body alone, without header and footer.

The compressed bytes of a file, and therefore its footer hash, depend on the compressor
and do not identify content. The content hash does not name the dimension. Two programs
get equal hashes when they write the same block version and know the same block states.

---

## 5. Indexed world (kind 0, mode 1)

An indexed file is only ever appended to. Its bytes depend on the order of the saves, so
two files with equal content can differ.

### 5.1 Frames

Everything between the header and the last footer is a frame or an older footer. A frame
has no marker of its own; the directory or a footer gives its offset, length and hash.
Bytes that no directory names are garbage and are allowed.

| frame | content | dictionary |
|-------|---------|------------|
| record | §5.2 | yes |
| palette segment | §5.3 | yes |
| metadata | §5.4 | yes |
| dictionary | a Zstandard dictionary | no |
| directory | §5.5 | no |

An indexed file may have one shared Zstandard dictionary. The last column says which
frames are compressed with it. A frame that uses it names the dictionary's id in its
Zstandard header, so a decoder can tell the two apart. The id is not zero.

1. `[R]` The directory frame and the dictionary frame MUST be compressed without the
   dictionary, since they are read before it.
2. `[R]` With flag `Uncompressed` set, a dictionary MUST NOT be present.
3. `[R]` A dictionary frame MUST hold a dictionary in the format of RFC 8878, section 5,
   of at most 1 MiB.
4. `[R]` A frame, once decompressed, MUST end where its content ends.

### 5.2 Record frame

One frame holds one chunk record (§4.3), with these differences:

- `dx` and `dz` are absent. The directory has the position.
- In place of each `blobRef` stands the section blob itself (§3.3). There is no blob
  table.
- References count through the palettes of §5.3.
- There is no default biome. Every section with biomes is present, and an absent one is
  `minecraft:plains`.

All other rules of §4 apply to the record. To replace a chunk, append a new record and
name it in the next directory. To delete a chunk, leave it out of the next directory.

### 5.3 Palette segments

The palettes grow in segments. Each segment is a frame.

```
block palette segment:   version  i32, then a block palette (§3.1)
biome palette segment:   a biome palette (§3.2)
```

`version` is the palette version of that segment, so states keep the version they were
written with. References count through all segments in directory order: if the first
segment has 10 entries, reference 10 is the first entry of the second one.

1. `[R]` A segment MUST have at least one entry.
2. `[R]` The directory MUST list segments in ascending order of file offset, with no
   repeats.
3. `[R]` All block segments together, and all biome segments together, MUST stay within
   the palette limit of §8.
4. `[W]` A segment's version MUST NOT be zero, and a segment MUST NOT repeat an entry of
   an earlier one.

An override index counts from the start of its own segment. A directory with no segments
is valid: a new file has none.

### 5.4 Metadata frame

The `settings` and `userData` blobs of §4.1, without `stats`. When there is no metadata
frame, both are empty.

### 5.5 Directory frame

```
kind             u8            0
mode             u8            1
flags            u32           §2.3
blockVersion     i32           §2.1
metadata         frameRef
dictionary       frameRef
blockSegN        uvarint
blockSeg[blockSegN]            frameRef
biomeSegN        uvarint
biomeSeg[biomeSegN]            frameRef
chunkN           uvarint
chunk[chunkN]:
  dx, dz         svarint × 2   position minus the previous entry's;
                               the first entry counts from (0, 0)
  offsetDelta    svarint       frame offset minus the previous entry's;
                               the first entry counts from 0
  length         uvarint       stored length of the record frame
  hash           u64           xxHash64 of the stored record frame

frameRef:
  offset         uvarint       file offset of the frame
  length         uvarint       stored length
  hash           u64           xxHash64 of the stored frame
```

The first four fields repeat the header and replace it: a reader takes kind, mode, flags
and block version from here.

1. `[R]` These four fields MUST follow the rules of §2.1 and §2.3 for an indexed world.
2. `[R]` Flag `Uncompressed` MUST agree with how the directory frame itself is stored.
3. `[R]` Entries MUST be sorted by strictly ascending Morton key, and positions MUST fit
   in 32-bit signed integers.
4. `[R]` A frame MUST start at offset 16 or later and end inside the file. Every running
   sum of `offsetDelta` MUST itself lie between 16 and the file size.
5. `[R]` The stored bytes of each frame MUST match its hash.
6. A reader SHOULD report a header that differs from these fields, and MUST NOT refuse the
   file for it when the magic and the version are intact.

Since the header may be the damaged part, do not trust its flags when you read the
directory. The first byte tells the two forms apart: a raw directory starts with 0, a
Zstandard frame with `0x28`.

### 5.6 Checkpoints and recovery

**Writing.** A checkpoint makes everything written so far durable:

1. Append the new palette segments, if any, and the metadata frame, if it changed.
2. Append the directory frame.
3. Flush the file to disk.
4. Append the footer, with the next generation and the offset of the previous footer.
5. Flush again.

The flush in step 3 comes first so that a footer never names frames that are not on disk.
A new file gets its header and an empty checkpoint right away.

**Valid footers.** A footer at offset `f` of an indexed file is usable when:

- its magic is `ELIP`;
- `dirOffset` is at least 16, `dirLength` is 1 to 4,294,967,295, and the directory ends at
  or before `f`;
- `prevFooter` is 0, or at least 16 and less than `f`;
- its hash matches, with the header image taken either from the file or rebuilt from the
  first four fields of the directory.

`generation` is not checked.

**Opening.** Try candidates in this order, and use the first checkpoint that is intact:

1. The footer in the last 44 bytes of the file.
2. Usable footers found by searching backwards for `ELIP`, newest first.
3. Usable footers reached through `prevFooter`.

```
candidates = []
add the footer at (file size - 44), if usable
for each "ELIP" from the end of the file to the start:
    stop when there are 64 candidates
    add the footer that ends there, if usable and not in the list
for each candidate c in the list:
    p = c.prevFooter
    while p is not 0, no footer at p was tried here or is in the list,
          and there are fewer than 256 candidates:
        stop the inner loop if the footer at p is not usable
        add it to the end of the list
        p = its prevFooter
```

A footer that is not usable is not a candidate, and its `prevFooter` is not followed.

A checkpoint is *intact* when its directory is valid, its metadata, dictionary and palette
segments are valid, and the hash of **every** record frame matches.

1. `[R]` A file without an intact checkpoint MUST be refused.
2. A failed read is not damage, and neither is a caller's limit (§8.2). A reader MUST
   report either one, and MUST NOT go on to an older checkpoint because of it.
3. `[R]` A reader MUST add up every `chunkN` it reads except the first, and refuse the
   file when the sum exceeds 16,777,216.

A read past the end of the file is damage, not a failed read. Rule 3 bounds the work that
forged footers can cause, and lets a healthy file be as large as §8 allows.

When the checkpoint in use is not the one at the end of the file, chunks saved later are
lost, and a reader should say so. A writer continues at the end of the file. Its next
footer points back to the footer in use.

`[W]` After opening a file with a damaged header, a writer MUST hash new checkpoints with
the header image rebuilt from the directory, not with the bytes in the file.

**Compaction.** To remove garbage, write a new file with the live chunks in Morton order
and rename it over the old one. The records must be encoded again, because the palettes
are built anew. A dictionary can be trained at this point.

### 5.7 Absent frames

A `frameRef` with length 0 means that there is no such frame.

1. `[R]` An absent `frameRef` MUST have offset 0 and hash 0.
2. `[R]` A palette segment MUST NOT be absent.

---

## 6. Structure (kind 1, mode 0)

A structure is a box of blocks with an anchor point. It has no biomes, light, scheduled
updates or settings.

```
metadata         §4.1; settings is empty, stats is absent
block palette    §3.1
biome palette    §3.2, with count 0
blob table       §3.4
size x, y, z     uvarint × 3   in blocks, each at least 1
origin x, y, z   svarint × 3   the anchor, for the application to use when pasting
cellPresence     bitset(cells)
for each set bit, ascending:
  layerN         uvarint       1 to 255
  blobRef[layerN]  uvarint
beN              uvarint
blockEntity[beN]:
  x, y, z        uvarint × 3   position in the box
  nbt            blob          without x, y and z, as in §4.4
entN             uvarint
entity[entN]     blob          NBT compound; Pos is relative to the box
```

The box is divided into cells of 16×16×16 blocks. Per axis there are
`ceil(size / 16)` cells, and `cells` is the product of the three counts. The cell at
(cx, cy, cz) has bit

```
(cx * cellsZ + cz) * cellsY + cy
```

1. `[R]` The settings blob MUST be empty and the biome palette MUST have no entries.
2. `[R]` The number of cells MUST stay within the limit of §8. Compute it in 64 bits and
   check it before you allocate anything.
3. `[R]` Each origin value MUST fit in a 32-bit signed integer.
4. `[R]` The layer rules of §4.3 apply to cells: the last layer of a present cell MUST NOT
   be air.
5. `[R]` A block entity MUST lie inside the box.
6. `[R]` The body MUST end with the last entity.
7. `[W]` Positions of a cell that lie outside the box MUST be air in every layer. A writer
   replaces other content there with air before it drops air layers.

---

## 7. World settings

Every field is optional. A reader ignores fields it does not know, and a writer keeps
them.

`[R]` A field listed in §7.1 MUST have the listed tag when it is present, because a time
stored as an Int is a second encoding of the same setting.

### 7.1 Fields

| field | tag | meaning |
|-------|-----|---------|
| `name` | String | display name |
| `spawnX`, `spawnY`, `spawnZ` | Int | spawn position |
| `time` | Long | time of day counter, in ticks |
| `timeCycle` | Byte | 1 if time advances |
| `rainTime` | Long | rain timer, in ticks |
| `raining` | Byte | 1 if it rains |
| `thunderTime` | Long | thunder timer, in ticks |
| `thundering` | Byte | 1 if it thunders |
| `weatherCycle` | Byte | 1 if the weather changes |
| `requiredSleepTicks` | Long | ticks players must sleep to skip the night |
| `currentTick` | Long | ticks since the world was created |
| `defaultGameMode` | Int | 0 survival, 1 creative, 2 adventure, 3 spectator |
| `difficulty` | Int | 0 peaceful, 1 easy, 2 normal, 3 hard |
| `tickRange` | Int | simulation distance, in chunks |

---

## 8. Limits

`[R]` A file that exceeds one of these limits is invalid, and a reader MUST refuse it.

The limits are inclusive: a value equal to one is valid.

| item | limit |
|------|-------|
| **Sizes** | |
| string (§1.1) | 65,535 bytes |
| blob (§1.1) | 16,777,216 bytes (16 MiB) |
| solid world or structure body, uncompressed | 536,870,912 bytes (512 MiB) |
| directory frame, uncompressed | 536,870,912 bytes (512 MiB) |
| any other frame, uncompressed | 67,108,864 bytes (64 MiB) |
| dictionary | 1,048,576 bytes (1 MiB) |
| any frame, as stored | 4,294,967,295 bytes |
| Zstandard window | 8,388,608 bytes (8 MiB) |
| **NBT, per blob** | |
| string or field name | 32,767 bytes |
| nesting depth (§8.1) | 64 |
| nested containers (§8.1) | 1,048,576 |
| **Palettes and blobs** | |
| block palette entries; biome palette entries | 1,048,576 each |
| properties of a block state | 64 |
| local palette of a section blob | 65,536 |
| blob table entries | 16,777,216 |
| palette segments in a directory | 1,048,576 of each kind |
| stored lengths of all palette segments of one kind, added up | the size of the file |
| **Worlds** | |
| chunks | 67,108,864 |
| sections of a chunk | 4,096 |
| layers of a section or cell | 255 |
| block layers of a file or indexed record (§8.1) | 4,194,304 |
| block entities, entities, scheduled updates | 1,048,576 of each per chunk |
| **Structures** | |
| size of one axis | 1,048,576 blocks |
| cells | 1,048,576 |
| block entities, entities | 1,048,576 of each per structure |
| **Recovery** (§5.6) | |
| footers tried | 256 |
| directory entries read after the first directory | 16,777,216 |

`[W]` A writer MUST refuse content that would break a limit, including the limits on whole
bodies and frames. In an indexed world such a checkpoint could not be opened again, and
every chunk saved since the previous one would be lost.

### 8.1 How to count

**NBT depth.** The root compound has depth 0. Every value, scalars included, is one deeper
than the compound or list that holds it. The elements of an array have no depth.

**NBT containers.** Readers and writers MUST count each compound and each list that is a
field of a compound or an element of a list. The root, arrays and scalars do not count.

**Block layers.** Add up `layerN` over all present sections or cells. For an indexed world
the limit applies to each record. Biomes do not count.

### 8.2 Hostile files

Readers MUST NOT crash on any input.

Check each count against the bytes that remain before you allocate memory for it. That is
not enough on its own, because small inputs can decode into large objects: a one-byte blob
reference becomes a layer of 4096 blocks, and a chunk record of 11 bytes becomes a chunk.
Readers MUST therefore also enforce the limits above on what a file decodes into.

These limits are what the format can represent, and a file within them can still need many
gigabytes. An implementation SHOULD let its caller set a lower limit, and SHOULD have a
moderate default. For such a limit:

1. A refusal MUST be reported as different from an invalid file.
2. A caller's limit MUST NOT raise a limit of this section.
3. It should count everything a file decodes into: chunks, layers, block entities, entities
   and scheduled updates.

---

## 9. Unknown content and the reference implementation

### 9.1 Unknown block states and biomes

A file can name block states or biomes that the program reading it does not have, such as
custom blocks or blocks of another game version. A load and a save must not lose them.

**Resolving a block state**

1. Upgrade the state from its block version to the program's version. The rules for this
   are data that Minecraft tools publish as "block state upgrade schemas"; they are not
   part of this format. An overridden entry MUST be upgraded from its own version, not
   from the palette version.
2. Give properties that the state does not list their default values.
3. Look up the exact name and properties. If there is no exact match, the state is unknown.

**Keeping unknown content**

1. In place of an unknown state, use a placeholder block, such as
   `minecraft:info_update`. In place of an unknown biome, use `minecraft:plains`.
2. Remember the original for every position: section, layer and index. Do the same for
   scheduled updates.
3. When you save, write the original wherever the placeholder is still in place. An unknown
   state keeps its original block version, as an override if that differs from the palette
   version.
4. `[W]` An unknown default biome MUST be kept for the sections that were absent because of
   it.

A tool that only reads files needs none of this. It can use names and properties as they
are. The one state with a special meaning is `minecraft:air` (§4.3), which has no
properties.

### 9.2 Reference implementation

This section is about the Go package `github.com/oriumgames/pile/format`. Nothing here
binds other implementations.

- **World directories.** A world is a directory with `overworld.pile`, `nether.pile` and
  `end.pile`. A file does not say which dimension it holds; the name does. Each file has its
  own copy of the settings and user data, and the overworld's copy is used.
- **Errors.** Invalid files give `ErrCorrupt`, `ErrChecksum`, `ErrUnsupportedVersion`,
  `ErrUnsupportedMode` or `ErrUnknownFlags`. A caller's limit, set with `MaxDecodedBytes`,
  gives `ErrDecodeBudget`. The default limit is 5 GiB.
- **Entity ids.** A missing `UniqueID` becomes xxHash64 of the chunk x and z (`i32` each) and
  the entity's index in the record (`u64`), with the top bit cleared; 0 becomes 1. This
  applies to chunks, not to structures.
- **Zstandard.** It accepts several concatenated Zstandard frames, and skippable frames,
  where this document says one frame. Writers should not rely on that.
- **Metadata only.** `ReadMeta` checks the header, the footer and the metadata of a solid
  file, and nothing after it.
- **Dictionaries.** Compaction trains a dictionary of up to 16 KiB when there are at least 16
  chunks with 64 KiB of records.

---

## 10. Step by step

### 10.1 Read a solid world or a structure

1. Check that the file has at least 60 bytes. For an indexed world, go to §10.3.
   Check the header (§2.1, §2.3) and the footer (§2.2).
2. Compute the hash over the stored bytes and compare it (§2.4).
3. Decompress the body, unless `Uncompressed` is set. Stop at 512 MiB.
4. Read the metadata, the two palettes and the blob table.
5. For a world, read `chunkN` and the records. Keep the previous position and Morton key.
   For a structure, continue as in §6.
6. For each blob reference, check that it is a number seen before or the next new one.
7. At the end, check that every blob was used, that no bytes remain and, with `StoreLight`
   set, that at least one section had light.

To read only the metadata, stop after the first part of step 4.

### 10.2 Write a solid world

1. Sort the chunks by Morton key. Refuse two chunks at one position.
2. For each section, reduce each layer to the states it uses, then drop air layers at the
   end (§4.3).
3. Count references. Sort and encode both palettes (§3.1, §3.2).
4. Choose the default biome (§4.7).
5. Write the records in order. Encode each layer as a section blob, and look up its bytes in
   the blob table. If they are new, give them the next number. Sort block entities, entities
   and scheduled updates (§4.8).
6. Put the body together: metadata, palettes, blob table, `chunkN`, records. Check its size
   and compress it.
7. Build the header, then the footer with its hash.
8. Write to a temporary file, flush it, and rename it over the old file.

A structure is written the same way, with cells in place of chunks and sections, and without
biomes.

### 10.3 Open an indexed world

1. Check the size, the magic and the version. Ignore the rest of the header for now.
2. Find a candidate footer (§5.6). Read its directory frame and check the hash.
3. Decode the directory frame and check its first four fields.
4. Check the hash of the dictionary frame, decompress it and load it. Then do the same for
   the metadata frame, and for each palette segment in order.
5. Read the chunk entries and check the hash of every record frame.
6. If anything is damaged, go to the next candidate.

To read a chunk, find its entry, read the frame, check the hash, decompress it and decode the
record (§5.2). The decoding itself is not part of opening, so a record with a correct hash
and invalid content gives an error only when that chunk is read.

### 10.4 Save to an indexed world

1. For each changed chunk, add its new block states and biomes to the end of the palettes in
   memory. Encode the record and append its frame.
2. Write a checkpoint (§5.6).

---

## 11. Worked example

`testdata/vectors/world_minimal.pile` is 116 bytes long. It holds one chunk at (0, 0) with
one section of stone, uncompressed.

```
off  bytes                    field                         value
  0  50 49 4C 45              header magic                  "PILE"
  4  02 00                    version                       2
  6  00                       kind                          0, world
  7  00                       mode                          0, solid
  8  18 00 00 00              flags                         DefaultBiome, Uncompressed
 12  0F 46 13 01              blockVersion                  18040335 (1.19.70.15)
 16  00                       settings                      blob of length 0
 17  00                       userData                      blob of length 0
 18  01                       block palette: count          1
 19  0F 6D 69 .. 6E 65        entry 0: name                 "minecraft:stone", 15 bytes
 35  00                       entry 0: propN                0
 36  00                       overrideN                     0
 37  01                       biome palette: count          1
 38  0F 6D 69 .. 61 6E        name 0                        "minecraft:ocean", 15 bytes
 54  01                       blob table: count             1
 55  01                       blob 0: paletteN              1
 56  00                       blob 0: ref 0                 0, stone
 57  00                       blob 0: width                 0, uniform
 58  01                       chunkN                        1
 59  00                       dx                            0
 60  00                       dz                            0
 61  07                       minSection                    -4 (block Y -64)
 62  01                       sectionN                      1
 63  01                       blockPresence                 section 0 is present
 64  01                       section 0: layerN             1
 65  00                       section 0: blobRef            0
 66  00                       biomePresence                 no section is present
 67  00                       beN                           0
 68  00                       entN                          0
 69  00                       tick                          0
 70  00                       updateN                       0
 71  00                       userData                      blob of length 0
 72  34 6D A7 8B 53 F5 A5 F7  footer hash                   0xF7A5F5538BA76D34
 80  00 × 8                   dirOffset                     0
 88  00 × 8                   dirLength                     0
 96  00 × 8                   generation                    0
104  00 × 8                   prevFooter                    0
112  45 4C 49 50              footer magic                  "ELIP"
```

The biomes of the section are all `minecraft:ocean`. That makes ocean the default biome: bit
3 of the flags is set, bits 16 to 31 hold its reference, 0, and the section is absent from
`biomePresence`.

The hash covers bytes 0 to 15, 16 to 71 and 80 to 115.
