# Bridge profile checks

Run `make test` for the SDK's own offline cases, including the exact JSON, body and title boundaries.
The large requests are constructed in memory. The tests measure the original escaped JSON before
the optional layout is separated.

Both `make ci` and `make conformance` run `make test-corpus`. It reads `testdata/profile-blocks/corpus.json` next to the Bridge specification
at `MUSTER_SPEC_URL`. It downloads this external test input into the ignored `bin/` directory.
`TestProfileCorpus` checks SHA-256 before decoding the input. The expected digest is
`597e8c05b0ea9ac98d78c0d81e98bfb522d09c3eacdf19e0e96756875ef8cc11`.
The SDK embeds only the MIT protocol specification. Review any corpus change together with
the corresponding schema and server checker before updating the pin.

To check a local copy, set `pin` to the absolute directory of a Muster checkout and
`image` to the image built from that same revision. Run the checks separately.

```sh
make MUSTER_SPEC_URL="file://$pin/api/bridge.yaml" ci
make MUSTER_SPEC_URL="file://$pin/api/bridge.yaml" MUSTER_IMAGE="$image" conformance
```

The checker must report exactly the expected PASS and SKIP sets. The four unattended
`minimal` runs also exercise original reply addresses, repeated edits, malformed blocks
and button removal against the running example. The interactive runs exercise push and
presses. The per-run outputs are in `bin/conformance/`.

For a separate compatibility run with a pinned Muster 0.2.5 image, use
the same fixture pin and select the earlier checker.

```sh
make MUSTER_SPEC_URL="file://$pin/api/bridge.yaml" MUSTER_IMAGE="$old_image" CHECKER_VERSION=0.2.5 conformance
```

This selects the original 19 checker steps. The current checker reports 21, including
`structured_blocks` and `edit_thread_reply`. Each run replaces `bin/conformance/`.
