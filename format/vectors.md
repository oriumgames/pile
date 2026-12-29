# Test files for pile, version 2

These files check an implementation of [format.md](format.md). They are in
`testdata/vectors/`. A reader must accept every valid file and conclude what the table
says, and must refuse every invalid one. Section numbers refer to format.md.

A good order to work in:

1. Read `world_minimal.pile`. Section 11 explains each of its 116 bytes.
2. Read the other valid files, and compare their content hash (§4.8) with the table.
3. Encode each solid world and structure again, and check that you get the same bytes.
4. Check that your reader refuses each invalid file.

Files whose names start with `golden_`, in `testdata/`, are regression fixtures of the Go
package. All of them are valid, and several are compressed.

## Valid files

All of them are uncompressed except `indexed_full.pile`, since compressed bytes depend on
the compressor (§4.8). The block version is 1.19.70.15.

| file | bytes | content hash | what it checks |
|------|-------|--------------|----------------|
| `world_minimal.pile` | 116 | `91e8c6cec870044e` | The smallest world with a block: a uniform section blob (§3.3) and the default biome (§4.7). |
| `world_empty_chunk.pile` | 98 | `4fefb9dd3629f90e` | A chunk without blocks declares its full height, with no section present (§4.3). |
| `world_waterlogged.pile` | 4,250 | `28e89decf80b9b4a` | Water in layer 1 above a layer 0 of air. The air layer is stored (§4.3). |
| `world_palette_256.pile` | 9,444 | `fb4a4515dab10a31` | A local palette of 256 entries has index width 1 (§3.3). |
| `world_palette_257.pile` | 13,561 | `95ba142a490128d1` | A local palette of 257 entries has index width 2. |
| `world_layers.pile` | 8,368 | `d5108c2981343ead` | Layer 0 stone, layer 1 air, layer 2 water. The air layer in the middle is stored (§4.3). |
| `world_default_biome.pile` | 8,352 | `6f3a8027be5b4bda` | Two biomes fill two sections each. The lower palette reference becomes the default (§4.7). |
| `world_dedup_morton.pile` | 4,267 | `ef62ac7b019e49be` | Four equal chunks share one blob (§3.4). Records are in Morton order (§4). |
| `world_collections.pile` | 4,586 | `b7008cb59ec12d52` | Block entities, entities, scheduled updates, a chunk tick, settings and user data, in the orders of §4.8. |
| `world_light.pile` | 16,520 | `1113eb0c82dab5d4` | Light, also in sections without blocks (§4.6). |
| `world_stats.pile` | 224 | `91e8c6cec870044e` | Statistics (§4.2). The content hash equals that of `world_minimal.pile`, since it leaves them out. |
| `world_preserved.pile` | 4,300 | `6e69516ad3f7e38d` | Unknown block states of two versions, so two overrides (§3.1); a scheduled update that names one; an unknown default biome (§9.1). |
| `structure_edge_padding.pile` | 12,429 | `112eca7e745f2230` | A box of 17×3×18 blocks. The parts of its cells outside the box are air (§6). |
| `structure_full.pile` | 12,682 | `d9013d50fa9825cf` | A negative origin, an air layer below another layer, block entities, entities and user data (§6). |
| `indexed_torn.pile` | 400 | `91e8c6cec870044e` | The newest footer is destroyed. The reader must use the checkpoint before it, which holds one chunk (§5.6). |
| `indexed_full.pile` | 24,036 | `138060de51114925` | An indexed world with a history; see below. |

### indexed_full.pile

The bytes of an indexed file depend on how it was written (§5), so there is nothing to
reproduce here. A reader must find:

| item | value |
|------|-------|
| checkpoint | the newest one, at the end of the file, generation 3 |
| chunks | 22: (0, 0) to (4, 3), and (0, 4) and (1, 4) |
| settings | `name` "indexed vector", `time` 6000, `difficulty` 1 |
| user data | 23 bytes |
| dictionary | present, and needed to read the records |
| block palette segments | more than one |
| unknown states | none |
| block at (0, 0, 0) of chunk (0, 0), counted from the lowest block | `minecraft:bedrock` |

The file also holds records that the newest directory no longer names. A reader that looks
for records by scanning the file finds outdated ones.

## Invalid files

Each file is a valid one with one change. The footer hash was computed again after the
change, except in `neg_checkpoint_hash.pile`, so a reader has to find the actual fault.

### Header and footer (§2)

| file | fault |
|------|-------|
| `neg_header_magic` | The magic is not `PILE`. |
| `neg_header_version` | The version is 3. |
| `neg_header_kind` | The kind is 2. |
| `neg_header_mode` | The mode is 2. |
| `neg_header_structure_indexed` | A structure with mode 1. |
| `neg_header_block_version_zero` | `blockVersion` is 0. |
| `neg_flag_reserved_bit2` | Reserved flag bit 2 is set. |
| `neg_flag_reserved_bit8` | Reserved flag bit 8 is set. |
| `neg_flag_dimension_reserved` | Reserved flag bits 5 to 7 are set. |
| `neg_flag_default_biome_ref_without_flag` | `defaultBiomeRef` is not zero, but `DefaultBiome` is clear. |
| `neg_footer_magic` | The footer magic is not `ELIP`. |
| `neg_footer_generation_nonzero` | A solid file with a generation. |
| `neg_checkpoint_hash` | One byte of the body was changed and the hash was not. |

### Primitives (§1)

| file | fault |
|------|-------|
| `neg_uvarint_overlong` | A `uvarint` uses two bytes where one is enough. |
| `neg_bitset_padding_bits` | An unused bit of a bitset is set. |
| `neg_string_not_utf8` | A palette name is not UTF-8. |

### Palettes (§3.1, §3.2)

| file | fault |
|------|-------|
| `neg_palette_duplicate_entry` | The block palette holds the same state twice. |
| `neg_palette_property_order` | The property keys of a state are not in ascending order. |
| `neg_override_zero_delta` | The second override names the same entry as the first. |
| `neg_override_index_chain_wraps` | An override's delta wraps the 64-bit sum back to a lower index, which is itself in range. |
| `neg_override_zero_version` | An override has version 0. |
| `neg_override_same_version` | An override repeats the palette version. |
| `neg_biome_bare_name` | A biome name has no namespace. |
| `neg_biome_duplicate_name` | The biome palette holds the same name twice. |

### Section blobs (§3.3, §3.4)

| file | fault |
|------|-------|
| `neg_blob_uniform_width_nonzero` | One palette entry, but width 1. |
| `neg_blob_width_not_minimal` | Two palette entries, but width 2. |
| `neg_blob_refs_not_ascending` | The references are out of order. |
| `neg_blob_refs_duplicate` | A reference repeats. |
| `neg_blob_unused_palette_entry` | No index uses one of the palette entries. |
| `neg_blob_index_out_of_range` | An index is past the local palette. |
| `neg_blob_table_duplicate` | The table holds the same blob twice. |
| `neg_blob_table_unreferenced` | No record uses one of the blobs. |
| `neg_blob_id_first_use_order` | Blob 1 is used before blob 0. |

### Records (§4)

| file | fault |
|------|-------|
| `neg_record_keys_not_ascending` | Two records are not in Morton order. |
| `neg_record_duplicate_position` | Two records have the same position. |
| `neg_record_trailing_bytes` | A byte follows the last record. |
| `neg_section_present_with_no_layers` | A present section has `layerN` 0. |
| `neg_layer_count_over_max` | A section has 256 layers. |
| `neg_section_all_air` | A present section has one layer, and it is air. |
| `neg_section_trailing_air_layer` | The last layer of a section is air. |
| `neg_light_flags_zero` | A light entry with flags 0. |
| `neg_light_flags_reserved_bits` | A light entry with a reserved flag bit set. |
| `neg_block_entity_outside_span` | A block entity lies outside the record's sections. |
| `neg_block_entity_duplicate_position` | Two block entities at one position. |
| `neg_block_entity_out_of_order` | Block entities are not sorted. |
| `neg_scheduled_update_out_of_order` | Scheduled updates are not sorted. |

### NBT, statistics and settings (§1.5, §4.2, §7)

| file | fault |
|------|-------|
| `neg_nbt_keys_not_ascending` | The names in a compound are not in ascending order. |
| `neg_nbt_duplicate_keys` | A name repeats in a compound. |
| `neg_nbt_named_root` | The root compound has a name. |
| `neg_settings_wrong_tag` | The setting `time` is an Int. |
| `neg_stats_wrong_tag` | A statistic is an Int. |

### Structures (§6)

| file | fault |
|------|-------|
| `neg_structure_flag_set` | The flag `Stats` is set. |
| `neg_structure_biome_palette_nonempty` | The biome palette has an entry. |
| `neg_structure_block_entity_outside_box` | A block entity lies outside the box. |

### Indexed worlds (§5)

| file | fault |
|------|-------|
| `neg_indexed_prologue_stats_flag` | The directory sets the flag `Stats`. |
| `neg_indexed_prologue_block_version_zero` | The directory's `blockVersion` is 0. |
| `neg_indexed_empty_palette_segment` | A block palette segment has no entries. |

The first two faults are in the directory, and the header is valid. A reader that takes the
fields from the header accepts these files by mistake. Each file has one checkpoint only, so
there is no older one to fall back to.

## What the files do not cover

- Rules marked `[W]`: no single file can show a violation. Encoding the valid files again
  and comparing the bytes checks many of them.
- Most limits of §8, because the files would be too large. Test yours with a lowered limit.
- The Zstandard window limit (§2.5).
- Writing indexed files. Any layout that follows §5 is correct.

## Notes for this repository

`go test ./format -run TestConformanceVectors` checks every file with the Go reader. It also
runs a second reader, `vectorwalk_test.go`, which was written from the specification and
shares no code with the first. The second reader does not know blocks or metadata fields and
does not read indexed files, so it does not check `neg_section_all_air`,
`neg_section_trailing_air_layer`, `neg_settings_wrong_tag`, `neg_stats_wrong_tag` and the
`neg_indexed_*` files.

The format is frozen, so the tests refuse to regenerate these files. The two manifests in
`testdata/vectors/` hold a hash of each file for that purpose. `indexed_full.pile` is written
by the `-mkindexedvector` test flag and not compared byte by byte.
