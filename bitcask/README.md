# Bitcask

A small Go implementation of [Bitcask](https://riak.com/assets/bitcask-intro.pdf), the log-structured key-value storage engine behind Riak. It's a learning project. It aims to be correct under concurrency and crashes, and it notes where it follows or departs from Riak's Bitcask, LevelDB and RocksDB.

**Contents**

- [How it works](#how-it-works)
- [Usage](#usage)
- [On-disk format](#on-disk-format)
- [Write path](#write-path)
- [Read path](#read-path)
- [Merge](#merge)
- [Recovery](#recovery)
- [Concurrency](#concurrency)
- [Limitations and future work](#limitations-and-future-work)
- [Code layout](#code-layout)

## How it works

```
             Put / Delete                          Get
                  │                                 │
                  ▼                                 ▼
   ┌──────────────────────────────┐     ┌────────────────────────┐
   │ keyDir (in memory)           │◀────│ key → file, offset,    │
   │ key → latest entry's location│     │       value size, seq  │
   └──────────────────────────────┘     └────────────────────────┘
                  │ append                          │ one read
                  ▼                                 ▼
   1.data   4.data   7.data  ...  9.data (active, append-only)
     ▲         ▲
     └─ merge rewrites the live entries of old files into new files (+ .hint)
```

- **Every write is appended** to the active data file. Nothing on disk is ever updated in place.
- **The keyDir**, an in-memory hash map, points each key at the location of its latest value. A read is one map lookup plus one disk read.
- **Deletes append a tombstone** and remove the key from the keyDir.
- **Old values and tombstones pile up.** Merge rewrites the live entries of files that are mostly dead into new files and deletes the old ones.
- **On startup**, the keyDir is rebuilt from the files: from hint files where they exist, and by scanning data files otherwise.

## Usage

The package is `main` for now, so it's used from [main.go](main.go):

```go
db, err := Open("data")       // creates the directory or recovers what's in it
if err != nil { ... }
defer db.Close()

db.StartMerger(time.Minute)   // optional: background compaction

db.Put([]byte("k"), []byte("v"))
v, err := db.Get([]byte("k")) // errors.Is(err, ErrKeyNotFound) if missing or deleted
db.Delete([]byte("k"))
```

| Method               | What it does |
|----------------------|--------------|
| `Open(dir)`          | Opens the store in `dir`, creating it if needed. It rebuilds the keyDir and file stats from the files there, then starts a fresh active file. See [Recovery](#recovery). |
| `Put(k, v)`          | Appends an entry and points the keyDir at it. |
| `Delete(k)`          | Appends a tombstone and removes the key from the keyDir. |
| `Get(k)`             | Looks up the keyDir and reads the entry, checking its CRC. Returns `ErrKeyNotFound` for missing or deleted keys. |
| `Merge()`            | Compacts the files that have enough dead space. See [Merge](#merge). |
| `StartMerger(every)` | Runs `Merge` in the background whenever a file becomes worth merging, and every `every` as a fallback, until `Close`. |
| `Close()`            | Stops the merger, waits for a running merge, and closes all files. Safe to call twice. |

Run the demo and the tests:

```bash
go run .            # writes and reads 10,000 keys in the current directory
go test -race ./...
```

Running the demo again reopens the same files: recovery loads them, and writing continues in a new file.

## On-disk format

A store is a directory of numbered files:

- **`N.data`:** data files, an append-only sequence of entries.
- **`N.hint`:** an index of one data file. Only files written by merge have one.

All file numbers come from **one counter** (`nextFileID`), whether the file was written by `Put` or by merge, so a number is never reused. A higher number does **not** mean newer data, because merge writes old entries into new files. [Sequence numbers](#sequence-numbers) decide which write is newer.

### Data entry

| Field  | Size | Notes                                                       |
|--------|------|-------------------------------------------------------------|
| crc    | 4    | CRC32 (IEEE) over every byte after it                       |
| seq    | 8    | sequence number: +1 on every `Put`/`Delete`, higher = newer |
| ksz    | 4    | key length                                                  |
| vsz    | 4    | value length                                                |
| flag   | 1    | `0` = value, `1` = tombstone                                |
| key    | ksz  |                                                             |
| value  | vsz  | empty for tombstones                                        |

The header is 21 bytes. All integers are little-endian.

### Hint record

There is one hint record per entry in the matching data file. Recovery can then rebuild the keyDir without reading any values.

| Field  | Size | Notes                                      |
|--------|------|--------------------------------------------|
| crc    | 4    | CRC32 (IEEE) over every byte after it      |
| seq    | 8    | copied from the data entry                 |
| ksz    | 4    | key length                                 |
| vsz    | 4    | value length                               |
| flag   | 1    | `1` = a tombstone that merge kept          |
| offset | 8    | where the entry starts in the `.data` file |
| key    | ksz  |                                            |

The header is 29 bytes.

## Write path

`Put` and `Delete` share one function, `put`. Under the write lock it:

1. takes the next sequence number
2. encodes the entry and writes it at the end of the active file
3. marks the key's previous entry as dead in that file's [stats](#choosing-files)
4. points the keyDir at the new entry, or removes the key for a tombstone
5. once the active file reaches `maxFileSizeBytes` (64 KiB), switches to a new active file with the next file number

A file can therefore end up one entry larger than `maxFileSizeBytes`.

### Sequence numbers

Every entry carries an 8-byte sequence number. It goes up by one on every `Put` and `Delete`, merge copies it unchanged, and it is also kept in the keyDir. It exists because merge breaks positional order. Once old entries are rewritten into new files, "a later file or a larger offset is newer" no longer holds, so recovery needs another way to tell which copy of a key is the latest.

- **It is assigned under the same lock that updates the keyDir.** The order of sequence numbers therefore always matches the order the keyDir saw the writes in.
- **The counter isn't stored anywhere.** `Open` sets it to the highest sequence number on disk plus one.
- **Why not a timestamp?** The Bitcask paper uses a `tstamp` in seconds. Two writes in the same second would tie, and a clock that jumps backwards would make a newer write look older. LevelDB and RocksDB use sequence numbers for the same reason.

### Durability

`Put` does **not** fsync, which matches Riak's default (`sync_strategy = none`) and LevelDB/RocksDB's `sync = false`.

| Failure | What happens to recent writes |
|---|---|
| The process crashes | **Nothing is lost.** The data is already in the OS page cache. |
| The OS crashes or the power fails | The last few seconds of writes can be lost. The last entry may be half-written, and [recovery](#recovery) cuts it off. |

Merge does fsync, because it deletes files. See [Running a merge](#running-a-merge).

## Read path

`Get` takes the read lock, looks the key up in the keyDir and reads the entry. The read lock is **held during the disk read**, so merge can't close or delete the file mid-read.

The entry's CRC is checked. If the entry's key doesn't match the requested key, or the entry is a tombstone, the keyDir itself is wrong. That's reported as an index error, not as a missing key.

## Merge

### Live and dead entries

An entry is **live** when the keyDir points at it. Everything else in a file is **dead**:

- an older value of a key that was overwritten
- the value of a key that was deleted
- tombstones themselves (the keyDir never points at a tombstone)

Merge copies live entries, plus the tombstones that are still needed, into new files, then deletes the old files.

### Choosing files

Rewriting a file costs I/O, so merge only rewrites files where it pays off. Rewriting data that hasn't changed is called **write amplification**, and it is the main cost of compaction in both Bitcask and LSM trees.

Every data file has stats (`fileStats`): total keys and bytes, live keys and bytes, and the smallest sequence number in the file (`minSeq`). They are kept up to date as things happen:

| Event | Effect on stats |
|-------|-----------------|
| `Put` writes an entry | active file: +1 total, +1 live |
| `Delete` writes a tombstone | active file: +1 total (never live) |
| A key is overwritten or deleted | the file holding the old version: −1 live |
| Merge copies an entry | output file: +1 total, **not** live yet |
| Merge points the keyDir at the copy | output file: +1 live |
| A file is merged away | its stats are dropped |

A copy only counts as live once the keyDir points at it. If a concurrent `Put` wins over a copy, or a merge fails partway, the copies stay correctly counted as dead.

A file is merged when **either** threshold is reached:

- **Fragmentation ≥ 40%:** at least 40% of its entries are dead. This is Riak's default.
- **Dead bytes ≥ half of `maxFileSizeBytes`:** catches files with a few large dead values.

The active file is never merged. The thresholds are fields (`mergeTriggerFragmentation`, `mergeTriggerDeadBytes`), so tests can set them to 0 to merge everything.

### When merge runs

`StartMerger` runs a background goroutine that merges in two situations:

- **Event-driven.** `Put` wakes the merger when:
  - an older file **crosses** a threshold. It fires only at the crossing, so a file that keeps failing to merge can't trigger a merge on every `Put`.
  - the active file rotates and the file just closed already qualifies. It may have crossed a threshold while it was active, when merge had to skip it.
- **Timer fallback:** every `every`.

LSM trees are event-driven: they recompute a compaction score when the data changes shape. Riak's Bitcask is timer-driven: Riak periodically asks whether any file needs merging. This implementation does both.

The wake-up is a channel with room for one signal, sent without blocking. If a signal is already waiting, new ones are dropped, because one `Merge` handles every file that qualifies at that point. `merger.wg` lets `Close` wait for the goroutine to exit.

### Running a merge

`Merge` holds `mergeMtx` throughout, so only one merge runs at a time. It picks the qualifying files and processes them **oldest first** (by `minSeq`); [tombstones](#tombstones) explains why. For each file:

1. **Copy phase.** Scan the file. Copy each live entry, and each tombstone that is still needed, into the merge's current output file. This is the slow part, so it holds the store's lock only briefly for each entry. `Put`, `Delete` and `Get` keep running.
2. **Switch-over,** under the write lock:
   - fsync the output.
   - For each copied key, point the keyDir at the copy **only if it still points at the original**. If a `Put` or `Delete` changed the key during the copy phase, the newer write wins.
   - Delete the old file and its hint.

Output files:

- **Always new.** An output file is created on the first copy, so a merge with nothing to copy writes nothing. A new one is started when the current one is full. Each output is an `N.data` + `N.hint` pair.
- **Ordinary files once the merge finishes.** A later merge picks them up like any other file. No merge appends to an older merge's output.
- **Durable before anything is deleted.** The directory is fsynced when an output file is created, because syncing a file makes its contents durable but not its name. Without it, a crash could lose the new file after the old one is already gone.

The state of one merge (`out`, the output being written, and `outputs`, every file it created) lives in a `mergeRun`.

**A write during the copy phase.** Say merge has copied `b`, and then a `Delete(b)` lands before the switch-over. The switch-over sees that the keyDir no longer points at the original and leaves it alone, so `b` stays deleted. The copy that was already written to the output is dead. It is ordinary garbage, and a later merge removes it.

### Tombstones

Merge only rewrites some files, so dropping every tombstone it sees could bring deleted keys back:

```
1.data:  put(k, "v1")   ← mostly live, NOT merged
2.data:  delete(k)      ← mostly dead, merged
```

If merge dropped the tombstone and deleted `2.data`, a restart would find `k = "v1"` in `1.data` with nothing saying it was deleted.

**Rule: a tombstone can be dropped only if no remaining file could hold an older value of its key.** Files don't record which keys they hold, so the check is conservative. A tombstone with sequence number `S` is kept if any other file has `minSeq < S`. Two kinds of file don't count:

- **the tombstone's own file,** which is being merged away
- **this merge's own outputs.** They hold copies of values that were live when copied, and a live value is always newer than any tombstone for the same key in the files being merged. Otherwise the tombstone would have removed it from the keyDir.

A file that **failed** to merge, for example because it is corrupted, is still on disk, so it still counts. Merging oldest first means the older files that might hold a deleted value have often been merged away by the time merge reaches the tombstone, so more tombstones can be dropped. A kept tombstone gets a hint record with `flag = 1`.

LSM trees follow the same rule: a tombstone can only be dropped once nothing older remains below it. RocksDB drops them when compacting into the bottom level.

**Example 1: the tombstone is dropped.** Assume tiny files that rotate after a few entries.

```
seq 1  put(a)      ┐
seq 2  put(k)      │
seq 3  put(k)      ├─ 1.data   2 of 4 dead (50%) → selected
seq 4  put(b)      ┘
seq 5  delete(k)   ┐
seq 6  put(c)      ┘─ 2.data   1 of 2 dead (50%) → selected
                      3.data (active)
```

Merge runs `[1.data, 2.data]`, oldest first.

1. Merging `1.data`:
   - `a` is live → copied into a new output, `4.data`.
   - Both `k` entries are dead (overwritten, then deleted) → skipped. **The old values of `k` are gone.**
   - `b` is live. `4.data` is full, so a new `5.data` is started → `b` is copied there.
   - Switch-over, then `1.data` is deleted.
2. Merging `2.data`:
   - `k`'s tombstone (seq 5). The other files are `3.data` (`minSeq` ≥ 7), `4.data` (`minSeq` 1) and `5.data` (`minSeq` 4). `4.data` and `5.data` are this merge's outputs and don't count → **dropped**.
   - `c` is live → copied into `5.data`.
   - Switch-over, then `2.data` is deleted.

If the outputs counted, `4.data` would force the tombstone to be kept, even though it only holds `a`. That's why `mergeRun` tracks every output it created, not just the current one.

**Example 2: the tombstone is kept.**

```
seq 1  put(a)      ┐
seq 2  put(k)      ├─ 1.data   1 of 3 dead (33%)  → not selected
seq 3  put(b)      ┘
seq 4  delete(k)   ┐
seq 5  put(c)      ┘─ 2.data   2 of 2 dead (100%) → selected
seq 6  put(c)      ── 3.data (active), overwrites c
```

Merge runs only `[2.data]`.

- `k`'s tombstone (seq 4): `1.data` has `minSeq` 1 < 4 and stays on disk → **kept**. It is copied into a new `4.data`.
- The old `c` is dead → skipped. Then `2.data` is deleted.

`1.data` really does still hold `put(k)`, so the tombstone is what keeps `k` deleted across a restart. It can go once `1.data` has been merged, which skips the dead `k`. After that, nothing older than seq 4 remains, and the next merge of `4.data` drops it.

**Other cases where a tombstone is kept:**

- **The older file failed to merge,** for example because it is corrupted.
- **A write during the copy phase left a dead copy** in a merge's output, as described under [Running a merge](#running-a-merge). The tombstone for it is in the active file, so that merge never sees it. A later merge does, and by then the output is an ordinary older file with a smaller `minSeq`, so the tombstone is kept. That's correct, since the dead copy is still there.
- **A false positive.** If `1.data` in Example 2 held no `k` at all, its `minSeq` would still keep the tombstone. That's wasteful but not wrong.

### Corrupted entries

If merge finds an entry whose CRC doesn't match, **merging that file fails and the file is kept.** Skipping the bad entry and deleting the file would destroy data the keyDir may still point at. LevelDB and RocksDB behave the same way: compaction fails on a bad checksum and leaves its inputs alone, and repair is a separate, deliberate step.

After that, merge **skips the file** (`corruptFiles`) instead of retrying it on every run. A retry can't fix corruption; it would only copy the same good entries again and fail again. The file stays on disk and still counts for the tombstone rule. The skip list lives in memory only. On the next `Open`, recovery truncates the file at the bad entry; see [Recovery](#recovery).

## Recovery

`Open(dir)` rebuilds everything that lives only in memory: the keyDir, the file stats, `nextSeq` and `nextFileID`.

1. **List the files.** Every `<number>.data` is loaded. A `.hint` file whose `.data` file is gone is deleted. A crash between merge's two deletes can leave one behind, and a later file that reused its number would otherwise be loaded through the stale hint.
2. **Load each file** from its hint file if it has a usable one, and otherwise by scanning the data file.
   - A hint is usable only if every record passes its CRC **and** the records tile the data file: each record's entry starts where the previous one ended, and the last one ends where the data file ends. A crash during the merge that wrote the hint shows up as a mismatch at the end. The same check also catches a missing, duplicated or misplaced record, which a single total (sum of sizes, or end of the last record) could miss if two mistakes cancelled out. If the hint isn't usable, it is deleted and the data file is scanned instead.
   - The whole hint is checked before any of it is applied, so a bad hint never leaves half its records in the keyDir.
3. **The highest sequence number wins, whatever order files load in.** File numbers say nothing about age. Recovery also remembers the sequence number of each **tombstone** it sees. Otherwise a `delete(k)` loaded first would be undone by an older `put(k)` loaded after it. That map is discarded after loading.
4. **An equal sequence number is the same write found twice,** not a conflict. For example, merge copied an entry, then crashed before deleting the original. The first copy found stays, and the other is counted as dead.
5. **Rebuild stats:** every entry is counted as dead while loading, which also sets `minSeq`. Then every entry the keyDir points at is marked live. Merge decisions therefore survive a restart.
6. **Delete files with no entries,** such as an active file nothing was written to. Otherwise one would pile up on every restart.
7. **Set the counters:** `nextSeq` = highest sequence number seen + 1, and `nextFileID` = highest file number + 1.
8. **Start a fresh active file,** as Riak's Bitcask does. Old files stay immutable, and nothing is ever appended after a damaged tail.

**Damaged entries.** A crash in the middle of a write leaves a damaged last entry: cut short, zero-filled, or failing its CRC. When scanning, recovery stops at the first such entry and **truncates** the file there. Without that, merge would fail on the file every time. This is "point-in-time" recovery, RocksDB's default for its write-ahead log.

**A crash in the middle of a merge** needs no special handling. A leftover output either has a valid hint, or it's scanned and truncated like any other file. Its duplicate entries are handled by step 4.

## Concurrency

| Lock | Protects | Held by |
|---|---|---|
| `mtx` (`RWMutex`) | keyDir, file handles, file stats, sequence and file-number counters | `Get` (read lock); `Put`/`Delete` (write lock); `Merge` briefly per step |
| `mergeMtx` (`Mutex`) | one merge at a time, plus `corruptFiles` | `Merge`, `Close`, `Open`, for their whole duration |

- **Lock order:** `mergeMtx` is always taken before `mtx`, never while holding it, to avoid deadlocks.
- **Go mutexes aren't re-entrant.** Helpers that expect the caller to already hold `mtx` end in `Locked` (for example, `statsLocked` and `activeFileLocked`).
- **`Close`** closes the merger's stop channel, waits for the goroutine to exit, and then takes both locks to close files. `closeOnce` makes it safe to call twice.

## Limitations and future work

**Design trade-offs (deliberate):**

- **No fsync on `Put`.** See [Durability](#durability). A `SyncOnPut` option, or group commit as LevelDB and RocksDB do, could be added.
- **The tombstone check is conservative.** One old, fully live file that never qualifies for merging keeps every newer tombstone alive, even for keys it never held. A per-key check would be precise, and LSM trees make that cheap with Bloom filters.
- **Kept tombstones get re-merged.** An output made only of kept tombstones looks 100% dead, so the timer keeps rewriting it while they're still needed. It's correct, but wasted work.
- **A bit flip in the middle of a file looks like a torn tail,** so recovery also loses the entries after it in that file. Telling the two apart needs a framed format, like LevelDB's 32 KB log blocks.
- **One partly filled file per restart.** Small, mostly live files never qualify for merging. Riak merges small files separately (`small_file_threshold`).

**Not done yet:**

- A lock file on the directory, so two processes can't open the same store.
- `ErrClosed` from operations after `Close`.
- A guard against corrupted size fields: a garbage length can make `readDataEntry` allocate a huge buffer.
- A single-read `Get` that uses the value size in the keyDir. Benchmark first.

## Code layout

| File              | What's in it |
|-------------------|--------------|
| `bitcask.go`      | `BitCask` struct, `Open`/`Close`, file stats, write path, read path |
| `merge.go`        | `Merge`, `StartMerger`, file selection, tombstone rule, merge output files |
| `recovery.go`     | What `Open` does to rebuild state from disk: loading hint and data files, truncating damaged tails |
| `format.go`       | On-disk formats: `dataEntry` and `hintRecord`, how they are encoded and read |
| `main.go`         | Demo program |
| `bitcask_test.go` | Tests, grouped by area: basics, formats, merge, tombstones, file selection, concurrency, recovery |

## References

- [Bitcask: A Log-Structured Hash Table for Fast Key/Value Data](https://riak.com/assets/bitcask-intro.pdf) (the original paper)
- [Riak's Bitcask source](https://github.com/basho/bitcask)
- [RocksDB wiki](https://github.com/facebook/rocksdb/wiki): compaction, tombstones, WAL recovery modes
