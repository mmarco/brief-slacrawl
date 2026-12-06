# slacrawl source snapshots

These local snapshots contain the Brief-maintained slacrawl source for the 2 pinned platforms. Each `source/` folder contains the upstream MIT `LICENSE`. The folders contain no Git history or executable release assets.

| Platform | Source | Exact pin |
| --- | --- | --- |
| macOS | `macos/source/` | `brief-v0.2.9`, commit `08151e63aff1fa496d1d1d15394377aae14c942d` |
| Windows ARM64 | `windows-arm64/source/` | `brief-v0.2.6-windows-arm64-0dc27f48`, base commit `c375da3b112c363926398d50ce485e506c829632`, plus the pinned patch |

The Windows `source/` folder contains the patched build input. The source manifest in `windows-arm64/provenance/` describes the base Git tree. The patch and build lock describe the change from that tree. The Windows provenance folder also contains the release build instructions, toolchain lock, and checksum record.

The macOS provenance folder contains Brief's helper lock and the release checksum record. The source folder matches the pinned release tag's Git tree. The release archive hash matches the helper lock. This snapshot does not claim a local rebuild of the macOS executable.

For the macOS pin, read `macos/provenance/slacrawl.lock.json` and `macos/provenance/checksums.txt`. For the Windows ARM64 pin, read `windows-arm64/provenance/slacrawl.source.lock.json`, `slacrawl.build.lock.json`, `slacrawl-win32-arm64.patch`, and `REPRODUCE-windows-arm64.md` in that folder. Keep this snapshot local until the full review approves a destination.
