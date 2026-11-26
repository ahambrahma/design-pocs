# Bitcask POC

A small Go implementation of [Bitcask](https://riak.com/assets/bitcask-intro.pdf), the log-structured key-value storage engine from Riak.

## Core idea

- Every write is **appended** to the active data file. Nothing is updated in place.
- An in-memory hash index, the **keyDir**, maps each key to the location of its latest value: file, offset and value size.
- A read is one index lookup plus one disk read.
- Old values and deleted keys pile up on disk. **Merge** rewrites only the live entries into new files and deletes the old ones.

## Code layout

| File         | What's in it |
|--------------|--------------|
| `bitcask.go` | `BitCask` struct, `Open`, `Close`, `Put`/`Delete`/`Get`, per-file stats, recovery |
| `merge.go`   | `Merge`, `StartMerger`, file selection and merge files |
| `format.go`  | On-disk formats: `dataEntry`, `hintRecord`, encode and read |
| `main.go`    | Small demo program |

## On-disk formats

Data files are named `N.data`. All files, whether written by `Put` or by merge, take their number `N` from one counter, so a number is never reused. A higher number does **not** mean newer data, since merge writes old entries into new files. Sequence numbers say which write is newer. Only merge output has a hint file, `N.hint`.

### Data entry (`N.data`)

| Field  | Size | Notes                                                   |
|--------|------|---------------------------------------------------------|
| crc    | 4    | CRC32 (IEEE) over every byte after it                   |
| seq    | 8    | sequence number: +1 on every `Put`/`Delete`, higher = newer |
| ksz    | 4    | key length                                              |
| vsz    | 4    | value length                                            |
| flag   | 1    | `0` = normal, `1` = tombstone (delete)                  |
| key    | ksz  |                                                         |
| value  | vsz  | empty for tombstones                                    |

All integers are little-endian. The header is 21 bytes.

### Hint entry (`N.hint`, merge output only)

One per entry in the matching merge data file, so a restart can rebuild the keyDir without reading values. Recovery uses a hint only if every record passes its CRC and the records end exactly where the data file ends; otherwise it scans the data file.

| Field  | Size | Notes                                        |
|--------|------|----------------------------------------------|
| crc    | 4    | CRC32 (IEEE) over every byte after it        |
| seq    | 8    | copied from the data entry                   |
| ksz    | 4    | key length                                   |
| vsz    | 4    | value length                                 |
| flag   | 1    | `1` = tombstone that merge kept              |
| offset | 8    | where the entry starts in the `.data` file   |
| key    | ksz  |                                              |

The header is 29 bytes.

## Operations

| Method               | What it does |
|----------------------|--------------|
| `Open(dir)`          | Opens the store in `dir` (creating it if needed), rebuilds keyDir and stats from the files there, and starts a fresh active file. See [Recovery](#recovery-phase-3-done). |
| `Put(k, v)`          | Appends an entry with the next sequence number and points keyDir at it. Starts a new active file (next file number) once the current one reaches `maxFileSizeBytes` (64 KiB). |
| `Delete(k)`          | Appends a tombstone (`flag=1`) and removes the key from keyDir. |
| `Get(k)`             | Looks up keyDir, reads the entry and checks its CRC. Returns `ErrKeyNotFound` for missing or deleted keys. |
| `Merge()`            | Compacts files with enough dead space. See [Merge design](#merge-design). |
| `StartMerger(every)` | Runs `Merge` in the background when a file becomes worth merging, plus every `every` as a fallback, until `Close`. |
| `Close()`            | Stops the merger, waits for any running merge, closes all files. |

### Concurrency

- `mtx` (an `RWMutex`) protects keyDir, the file handles, the file stats and the sequence and file-number counters. `Get` takes the read lock and `Put`/`Delete` take the write lock.
- `Put`/`Delete` take their sequence number under the same lock that updates keyDir, so sequence order always matches the order keyDir saw the writes in.
- `mergeMtx` makes sure only one merge runs at a time. It is always taken before `mtx`, never while holding it, to avoid deadlocks.
- `Merge` holds `mtx` only briefly, so normal reads and writes keep running while it works.

## Merge design
  
This is the design, modelled on Riak's Bitcask, and the phases it was built in. All three phases are done: phase 1 (file selection), phase 2 (sequence numbers, fresh output files, tombstones) and phase 3 (recovery).

### Live and dead entries

An entry is **live** when keyDir points at it. Everything else in a file is **dead**:

- an older value of a key that was overwritten
- the value of a key that was deleted
- tombstones themselves (keyDir never points at a tombstone)

Merge exists to reclaim dead space. It copies live entries, plus tombstones that are still needed, into new files and deletes the old files.

### Choosing which files to merge (phase 1, done)

Rewriting a file costs I/O, so merge only rewrites files that are worth it. Every data file has stats (`fileStats`): total keys and bytes, plus live keys and bytes. They are updated as things happen:

| Event | Effect on stats |
|-------|-----------------|
| `Put` writes an entry | active file: +1 total, +1 live |
| `Delete` writes a tombstone | active file: +1 total (never live) |
| A key is overwritten or deleted | the file holding the old version: −1 live |
| Merge copies an entry | merge file: +1 total, but **not** live yet |
| Merge switches keyDir to the copy | merge file: +1 live |
| A file is merged away | its stats are dropped |

A copy only becomes live once keyDir points at it. So if a `Put` wins the race against a merge, or a merge fails halfway, the copies it wrote are correctly counted as dead.

A file is merged when **either** trigger is reached:

- **Fragmentation ≥ 40%**: at least 40% of its keys are dead (Riak's default).
- **Dead bytes ≥ half of `maxFileSizeBytes`**: catches files with a few large dead values.

Files below both thresholds are skipped, so unchanged data isn't copied again and again. Rewriting data that didn't change is called **write amplification**, and it's the main cost of compaction in both Bitcask and LSM trees. The thresholds are fields (`mergeTriggerFragmentation`, `mergeTriggerDeadBytes`) so tests can set them to 0 to merge everything.

The active file is never merged.

### When merge runs

LSM trees don't compact on a timer. They recompute a compaction score whenever the data's shape changes, and compact as soon as a score crosses its limit. Riak's Bitcask is closer to a timer: Riak periodically asks Bitcask whether any file needs merging. This implementation does both:

- **Event-driven.** `put` wakes the background merger when:
  - an older (non-active) file **crosses** a threshold. This fires only at the crossing, not on every later write, so a file that keeps failing to merge can't trigger a merge on every `Put`.
  - the active file rotates and the file just closed already qualifies. It may have crossed a threshold while active, when merge had to skip it.
- **Timer fallback.** `StartMerger(every)` also runs `Merge` every `every`.

The wake-up is a channel with room for one signal, sent without blocking. If a signal is already waiting, new ones are dropped, since a single `Merge` handles every file that qualifies at that point.

### Corrupted entries

If merge finds an entry whose CRC doesn't match, **merging that file fails and the file is kept.** `Merge` returns `errCorruptEntry`, and `Get` for that key keeps reporting the corruption. Skipping the bad entry and deleting the file would destroy data keyDir may still point at. LevelDB and RocksDB behave the same way: compaction fails on a bad checksum and leaves its input files alone, and repair is a separate, deliberate step.

After that, merge **skips the file** (`corruptFiles`) instead of retrying it on every run. Retrying can't fix corruption; it would only copy the same good entries into new output and fail again. RocksDB similarly stops compacting once it hits corruption. The file stays on disk and still counts when deciding whether tombstones are needed. The skip list lives in memory only.

This is about corruption in the **middle** of an immutable file. A cut-off **last** entry, left by a crash during a write, is normal. Recovery handles it by cutting the file back to the last complete entry (see [Recovery](#recovery-phase-3-done)). Because recovery can't tell the two apart, a file with corruption in the middle is also truncated at the bad entry the next time it is scanned on `Open`.

### Sequence numbers (phase 2, done)

When the same key appears in several files, recovery has to decide which copy is newest.

- For files written by `Put`, position already says it: a later file is newer, and a larger offset within a file is newer.
- Merge output breaks that. Merge writes **old** entries into **new** files, so file number no longer means "newer".

So every entry carries an **8-byte sequence number** (`seq`) that increases by one on every `Put` and `Delete`:

- It is written into each data entry and hint entry, and kept in keyDir.
- Merge copies it unchanged.
- Recovery keeps, for each key, the copy with the **highest sequence number**. Two different writes never share one. An equal sequence number means the same write was found twice, for example a merge copy whose original wasn't deleted yet.
- It isn't stored separately. On `Open`, recovery sets the counter (`nextSeq`) to the highest sequence number it found plus one.

The Bitcask paper uses `tstamp` in seconds instead. Two writes in the same second tie, and a clock that jumps backwards can make a newer write look older. Sequence numbers are a deliberate step away from the paper, and they're how LevelDB and RocksDB order writes in their LSM trees.

### Fresh output files and one numbering scheme (phase 2, done)

- Every merge writes **new** output files (`N.data` + `N.hint`). An output file is created only when the first entry is copied, so a merge with nothing to copy writes nothing. A new output file is started when the current one reaches `maxFileSizeBytes`.
- Output files take their number from the **same counter** as files written by `Put` (`nextFileID`).
- Once a merge finishes, its output files are ordinary immutable files. A later merge picks them up like any other file once they have enough dead space. No merge ever appends to an older merge's output.
- The state of one merge (the output file being written, and which files it created) lives in a `mergeRun`.
- Before an old file is deleted, its copies are fsynced, and so is the **directory**, when each output file is created. Syncing a file only makes its contents durable, not its name, so without the directory sync a crash could lose the new file after the old one is gone.

### Tombstones must sometimes survive a merge (phase 2, done)

Dropping every tombstone was only safe while merge rewrote all old files at once. With selective merging it can bring deleted keys back:

```
1.data:  put(k, "v1")   ← mostly live, NOT merged
2.data:  delete(k)      ← mostly dead, merged
```

If merge drops the tombstone from `2.data` and deletes the file, a restart finds `k = "v1"` in `1.data` and nothing saying it was deleted, so `k` comes back.

Rule: **a tombstone can be dropped only if no remaining file could hold an older value of its key.** We don't track which keys each file holds, so the check is conservative. Each file's stats record the smallest sequence number in it (`minSeq`). A tombstone with sequence number `S` is copied forward if any other file has `minSeq < S`. Two kinds of file don't count:

- the tombstone's own file, which is being merged away
- this merge's own output. It holds tombstones and values that were live when copied. A live value is always newer than any tombstone for the same key in the files this merge reads, because otherwise the tombstone would have removed it from keyDir. That stays true even if the copy then loses a race with a concurrent `Delete`.

A file that **failed** to merge, for example because it's corrupted, is still on disk, so it still counts.

Merge processes files **oldest first** (by `minSeq`). By the time it reaches a tombstone, the older files that might hold the deleted value have often been merged away already, so more tombstones can be dropped.

Kept tombstones also get a hint record with `flag = 1`, so recovery sees them without reading the data file.

#### Worked examples

Assume tiny files that rotate after a few entries, and the 40% fragmentation threshold.

**Example 1: the tombstone is dropped.**

```
seq 1  put(a)      ┐
seq 2  put(k)      │
seq 3  put(k)      ├─ 1.data   2 of 4 dead (50%) → selected
seq 4  put(b)      ┘
seq 5  delete(k)   ┐
seq 6  put(c)      ┘─ 2.data   1 of 2 dead (50%) → selected
                      3.data (active)
```

Both old files qualify, and merge runs them oldest first: `[1.data, 2.data]`.

1. Merging `1.data`:
   - `a` is live → copied into a new output, `4.data`.
   - Both `k` entries are not live (the first was overwritten, then `k` was deleted) → skipped. **The old values of `k` are gone.**
   - `b` is live. `4.data` is full, so it is finished and a new `5.data` is created → `b` is copied there.
   - Switch-over: sync, point `keyDir` at the copies, delete `1.data`.
2. Merging `2.data`:
   - `k`'s tombstone (seq 5). The other files are `3.data` (active, `minSeq` ≥ 7), `4.data` (`minSeq` 1) and `5.data` (`minSeq` 4). `4.data` and `5.data` are this run's outputs, so they don't count. Nothing else is older than 5 → **dropped**.
   - `c` is live → copied into `5.data`.
   - Switch-over, then delete `2.data`.

If the outputs counted, `4.data` would force the tombstone to be kept, even though it holds only `a`. This is why `mergeRun` tracks every output it created (`outputs`), not just the one it's currently writing to (`out`).

**Example 2: the tombstone is kept.**

```
seq 1  put(a)      ┐
seq 2  put(k)      ├─ 1.data   1 of 3 dead (33%)  → not selected
seq 3  put(b)      ┘
seq 4  delete(k)   ┐
seq 5  put(c)      ┘─ 2.data   2 of 2 dead (100%) → selected
seq 6  put(c)      ── 3.data (active), overwrites c
```

Merge picks only `[2.data]`.

- `k`'s tombstone (seq 4): `1.data` has `minSeq` 1 < 4 and stays on disk → **kept**. It is copied into a new `4.data`, with a hint record that has `flag = 1`.
- The old `c` is dead → skipped. Then `2.data` is deleted.

This matters because `1.data` really does still hold `put(k)` at seq 2. Without the tombstone, a restart would find `k` there with nothing saying it was deleted, and `k` would come back.

The tombstone can go once `1.data` is merged, which skips the dead `k`. After that, nothing older than seq 4 remains, so the next merge of `4.data` drops it.

**Other cases where a tombstone is kept:**

- **The older file failed to merge,** for example because it's corrupted. It stays on disk, so it still counts (`TestMergeKeepsTombstoneWhenOlderFileFailsToMerge`).
- **A `Delete` happens during a merge.** Say a merge has copied `b` into its output, and before the switch-over a `Delete(b)` gets seq 7 and lands in the active file. The switch for `b` is skipped, so the output now holds a dead `b` at seq 4. This merge never sees that tombstone, because it's in the active file. A later merge does, and by then the output is an ordinary older file with `minSeq` 4 < 7, so the tombstone is kept. That's correct, since the dead `b` is still there.
- **A false positive.** If `1.data` in Example 2 held only `a` and `b`, with no `k`, its `minSeq` of 1 would still keep the tombstone. That's wasteful but not wrong (see the limitations below).

LSM trees have the same rule: a tombstone can only be dropped once nothing older remains below it. RocksDB, for example, drops tombstones when compacting into the bottom level.

**Known limitations:**

- **The check is conservative.** One old, fully live file that never qualifies for merging keeps every newer tombstone alive, even for keys that file never held. A per-key check (do any older files contain this key?) would be precise. LSM trees make that check cheap with Bloom filters.
- **Re-merging kept tombstones.** Tombstones count as dead, so a merge output made only of kept tombstones looks 100% dead. The timer fallback will keep rewriting it while those tombstones are still needed. It's correct, but wasted work. Event-driven wake-ups don't cause this, because they only fire on a threshold crossing or a rotation.

### Recovery (phase 3, done)

`Open(dir)` rebuilds everything that lives only in memory (keyDir, per-file stats, `nextSeq`, `nextFileID`) from the files in the directory.

1. **List the files.** Every `<number>.data` is loaded. A `.hint` file whose `.data` file is gone is deleted. A crash between the two removes in `removeFileLocked` can leave one behind, and a later file that reuses its number would otherwise be loaded through the stale hint.
2. **Load each file**, from its hint file if it has a usable one (only merge output does), otherwise by scanning the data file.
   - A hint is usable only if every record passes its CRC **and** the records end exactly where the data file ends. Anything else means a crash interrupted the merge that wrote it. The hint is then deleted and the data file is scanned instead. The whole hint is checked before any of it is applied, so a bad hint never leaves half its records in keyDir.
3. **The highest sequence number wins, whatever order files load in.** Merge output gets higher file numbers than the data it holds, so load order says nothing about age. Recovery also remembers the sequence number of each **tombstone** it has seen. Otherwise a `delete(k)` loaded first would be undone by an older `put(k)` loaded after it. That map is thrown away once loading is done.
4. **An equal sequence number is the same write found twice**, not a conflict. A merge that crashed before deleting its input, or whose copy lost a race with a concurrent write, leaves a copy with the original's sequence number. The first one found stays, and the other is counted as dead.
5. **Stats:** every entry is counted as dead while loading (which also sets `minSeq`). Then every entry keyDir points at is marked live. Merge decisions therefore survive a restart.
6. **Files with no entries are deleted:** an active file nothing was written to, or a file truncated to nothing. Otherwise one would pile up on every restart, since merge never picks a file without stats.
7. `nextSeq` = highest sequence number seen + 1, and `nextFileID` = highest file number + 1.
8. **A fresh active file is started on every `Open`**, as Riak's Bitcask does. Old files stay immutable, and nothing is ever appended after a damaged tail.

**Damaged entries (point-in-time recovery).** A crash in the middle of a write leaves a damaged last entry: cut short, zero-filled, or failing its CRC. While scanning, recovery stops at the first such entry and **truncates** the file there. If it didn't, merge would fail on that file every time. This is RocksDB's default policy for its write-ahead log (`kPointInTimeRecovery`).

A crash in the middle of a merge needs no special handling. Leftover output either has a good hint (step 2), or is scanned and truncated like any other file, and its duplicates are handled by step 4.

**Known limitations:**

- **A bit flip in the middle of a file looks like a torn tail,** so the entries after it in that file are lost too. Telling the two apart needs a framed format, like LevelDB's 32 KB log blocks.
- **One partly filled file per restart.** Small, mostly live files never qualify for merging, so frequent restarts leave many of them. Riak merges small files separately (`small_file_threshold`).
- **No lock on the directory.** Two processes opening the same directory would corrupt it. Riak takes a lock file for this.

## Status / TODO

Done:
- [x] Put / Get / Delete with tombstones
- [x] Data file rotation
- [x] CRC on data entries and hint entries
- [x] Merge with hint files and a concurrency-safe keyDir switch
- [x] Background merger (`StartMerger`) and `Close`
- [x] Merge phase 1: per-file stats and threshold-based file selection
- [x] Event-driven merge trigger (threshold crossing, rotation) with a timer fallback
- [x] A corrupted entry fails that file's merge instead of being skipped
- [x] Merge phase 2: sequence numbers, fresh output files with one numbering scheme, tombstone forwarding
- [x] Phase 3: `Open(dir)` and crash recovery

Not done:
- [ ] No fsync on the write path (`Put`/`Delete`), the same as Bitcask's default `sync_strategy = none`. Writes survive a process crash (they're in the OS page cache), but an OS crash or power loss can lose the last few seconds. Merge does fsync its output and the directory before deleting old files. An optional `SyncOnPut` could come later.
- [ ] Parked: single-read `Get` (needs `decodeDataEntry`; benchmark first), guarding against corrupted size fields (a garbage size can make `readDataEntry` allocate a huge buffer), `ErrClosed` after `Close`, a lock file on the directory.

## Run

```bash
cd bitcask && go run .
go test -race ./...
```

`main()` opens the store in the current directory, then writes and reads back 10,000 keys, creating `1.data`, `2.data` and so on. Running it again reopens the same files: recovery loads them and writing continues in a new file.
