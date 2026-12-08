# Xet reference vectors

These files come from the Hugging Face dataset `xet-team/xet-spec-reference-files`
(https://huggingface.co/datasets/xet-team/xet-spec-reference-files), published under the
Apache-2.0 licence. They are the reference outputs of the Xet protocol for
`Electric_Vehicle_Population_Data_20250917.csv`, exported from
https://data.wa.gov/Transportation/Electric-Vehicle-Population-Data/f6w7-q2d2/about_data.

- `*.chunk`: three chunks, each named by the string form of its chunk hash.
- `*.csv.chunks`: `<hash> <size>` per chunk of the CSV.
- `*.xet-file-hash`, `*.xet-xorb-hash`: the expected file and xorb hashes.
- `*.xorb.range-hash`: the expected verification hash over all chunks of the xorb.
- `aggregated_hashes_reference.json`: the literal `test_correctness` cases of
  `xet_core_structures/src/merklehash/aggregated_hashes.rs` in `huggingface/xet-core`
  (Apache-2.0), with the all-zero salt, which is the form `FileHash` computes.
- `*.csv.shard.verification-no-footer`: the shard a client uploads for the CSV: one file,
  verification entries, the SHA-256 metadata extension, and no footer. The parser accepts it.
- `*.csv.shard.verification`: the same shard with a footer. The upload format forbids a
  footer, so the parser refuses it.
- `*.csv.shard.dedupe`: a shard with a footer, as the global dedup query returns it. Refused
  for the same reason.
- `reference-xorb-prefix-3.xorb`: the first three chunks (63,492 bytes, headers included, no
  trailer) of the reference xorb `eea25d6e...`, byte for byte as the Rust client
  (`lz4_flex`) wrote them. Always-on tests decode it, so CI exercises real client output
  without `SINDRI_XET_REFERENCE_DIR`. `reference-xorb-prefix-3.chunks` lists their hashes and
  sizes, the first three lines of `*.csv.chunks`.
- `hfxet-1.8.0-bg4.xorb`, `hfxet-1.8.0-bg4.input`: a real xorb written by `hf_xet` 1.8.0
  (huggingface_hub's Xet client) uploading `hfxet-1.8.0-bg4.input` (196,608 bytes), captured
  from an upload to a Sindri server in a client spike. Every chunk uses the byte-grouping-4
  LZ4 scheme, and every LZ4 frame has block maximum size 64 KiB or 256 KiB. A test parses it
  with the default limits and checks the xorb hash, the file hash `c0e7af0b...`, and that
  the decoded chunks concatenate to the input. Unlike the reference files above, this vector
  is Sindri's own capture, not part of `xet-spec-reference-files`.
