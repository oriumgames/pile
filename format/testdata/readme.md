# Example files

These files help you to test a reader or writer that you wrote from
[format.md](../format.md).

Every `.pile` file in this directory has a `.json` file with its content:

| file | what is in it |
|------|---------------|
| `smallest` | One section of one chunk. Not compressed, so it is easy to read as bytes. |
| `empty` | A world without chunks. |
| `world` | Two dimensions with all kinds of content. |
| `many_states` | More than 256 block states, several biomes in one section, two layers. |
| `two_saves` | A second save that changed one chunk and deleted another. |
| `unfinished_save` | The same with a third save that broke off. It holds what `two_saves` holds. |
| `structure` | A structure with *nothing* in it. |
| `unusual` | Valid, but not as pile writes it: unknown parts, states with versions of their own, a state that is not used, and content in two compressed parts with checksums. |

In the JSON files

- `chunks` is sorted by dimension, X and Z. The overworld is the empty string. `x` and
  `z` are the coordinates of the chunk.
- `position` is X, Y, Z with X and Z from 0 to 15.
- `states` and each entry of `biomes` are lists of `[value, count]`: so many positions
  in a row have this value. The positions of a section are in the order
  `x * 256 + z * 16 + y`. `biomes` has one entry per section, from the lowest.
- `blocks` lists the stored sections by layer and then by section.
- Block states are written as `name[property=value,...]`. A byte ends with `b` and text
  is in quotes. A state with a version of its own ends with `@` and that version.
  Air never does. *Nothing* is written `nothing`.
- `ticks` of an update counts from `clock`.
- NBT, user data and unknown parts are in hexadecimal, exactly as they are stored.
- `unknownParts` lists those of the world data. Unknown parts of groups are not in the
  JSON.
- `biomes` is empty in structures. `origin` of a structure is its offset.
- Values of markers are objects with one field that names the type, except null, false,
  true, numbers of type 5, text and lists. Whole numbers and the IDs of entities are
  written as text, because JSON readers may round them.

Every file in [invalid](invalid) breaks one rule, which its name hints at. A reader must
refuse it when it opens the file or reads its only chunk, including its NBT.
The files whose names start with `newer_` are not broken. They need a later version, and a
good reader says so.
