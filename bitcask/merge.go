package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"time"
)

// Merge (compaction). Design: README.md, "Merge design"

// mergeUpdate is a keyDir change that merge applies only once the merge
// segment is synced, and only if the key still points at the old location.
type mergeUpdate struct {
	original keyDirEntry
	merged   keyDirEntry
}

// mergeSegment is one output file of a merge: N.data plus its hint file N.hint.
// Every merge writes fresh output files; once the merge is done they are
// ordinary immutable data files that later merges can pick up like any other.
type mergeSegment struct {
	dataPath   string
	hintPath   string
	dataFile   *os.File
	hintFile   *os.File
	dataOffset int64
	hintOffset int64
}

// mergeRun is the state of one Merge call. Only the goroutine running Merge
// touches it (it holds mergeMtx), so it needs no lock of its own.
type mergeRun struct {
	b       *BitCask
	out     *mergeSegment   // output being written; nil until the first copy
	outputs map[string]bool // data files this run created
}

// StartMerger runs a background goroutine that calls Merge whenever put wakes
// it (a file crossed a merge threshold, or a qualifying file stopped being the
// active file), and also every interval as a fallback. It runs until Close.
// Calling it more than once has no effect.
func (b *BitCask) StartMerger(interval time.Duration) {
	b.merger.once.Do(func() {
		b.merger.wg.Add(1)
		go func() {
			defer b.merger.wg.Done()
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for {
				select {
				case <-b.merger.stop:
					return
				case <-b.merger.wake:
				case <-ticker.C:
				}
				if err := b.Merge(); err != nil {
					fmt.Println("Background merge failed:", err)
				}
			}
		}()
	})
}

// wakeMerger asks the background merger to run Merge soon, without blocking.
// If a wake-up is already pending this one is dropped, since one Merge handles
// every file that qualifies. Does nothing useful if StartMerger wasn't called.
func (b *BitCask) wakeMerger() {
	select {
	case b.merger.wake <- struct{}{}:
	default:
	}
}

// Merge compacts the immutable data files (all but the active file) that have
// enough dead space to be worth it (see worthMergingLocked). Live entries, and
// tombstones that are still needed (see tombstoneNeeded), are copied into fresh
// output files, each with a hint file for recovery, and the old files are
// deleted. The full design is in README.md under "Merge design".
func (b *BitCask) Merge() error {
	b.mergeMtx.Lock()
	defer b.mergeMtx.Unlock()

	files := b.filesToMerge()
	if len(files) == 0 {
		return nil
	}

	run := &mergeRun{b: b, outputs: make(map[string]bool)}
	var mergeErrs []error
	for _, filePath := range files {
		if err := run.mergeFile(filePath); err != nil {
			fmt.Printf("Skipping cleanup of %s due to merge errors: %v\n", filePath, err)
			mergeErrs = append(mergeErrs, fmt.Errorf("merge %s: %w", filePath, err))
			if errors.Is(err, errCorruptEntry) {
				// Retrying can't fix corruption; it would only copy the same
				// entries into new output again. Like RocksDB, stop compacting it.
				b.corruptFiles[filePath] = true
			}
		}
	}
	if err := run.finish(); err != nil {
		fmt.Println("Error occurred while finishing merge output:", err)
		mergeErrs = append(mergeErrs, fmt.Errorf("finish merge output: %w", err))
	}
	return errors.Join(mergeErrs...)
}

// filesToMerge snapshots the immutable files worth merging, oldest data first
// (smallest minSeq first). By the time merge looks at a tombstone, the older
// files that might hold the deleted value have often been merged away already,
// so more tombstones can be dropped. Files known to be corrupted are skipped.
// Caller must hold b.mergeMtx.
func (b *BitCask) filesToMerge() []string {
	b.mtx.RLock()
	defer b.mtx.RUnlock()

	activeFilePath := b.activeFilePathLocked()
	var files []string
	for path := range b.filePtrs {
		if path != activeFilePath && !b.corruptFiles[path] && b.worthMergingLocked(path) {
			files = append(files, path)
		}
	}
	sort.Slice(files, func(i, j int) bool {
		return b.stats[files[i]].minSeq < b.stats[files[j]].minSeq
	})
	return files
}

// worthMergingLocked reports whether a file has enough dead space to be worth
// rewriting: either a large share of its keys is dead, or a lot of its bytes
// are. Mostly-live files are left alone so merge doesn't keep copying data
// that hasn't changed. Caller must hold b.mtx.
func (b *BitCask) worthMergingLocked(filePath string) bool {
	s, ok := b.stats[filePath]
	if !ok {
		return false
	}
	return s.fragmentation() >= b.mergeTriggerFragmentation ||
		s.deadBytes() >= b.mergeTriggerDeadBytes
}

// mergeFile copies the entries worth keeping from one file into the run's
// output, points keyDir at the copies, and deletes the old file.
func (r *mergeRun) mergeFile(filePath string) error {
	b := r.b
	b.mtx.RLock()
	file, ok := b.filePtrs[filePath]
	b.mtx.RUnlock()
	if !ok {
		return nil
	}

	updates, err := r.copyEntriesToKeep(filePath, file)
	if err != nil {
		return err
	}

	b.mtx.Lock()
	defer b.mtx.Unlock()

	// Make the copies durable before deleting the only other copy of the data.
	// (Copies in an earlier output file were synced when it filled up.)
	if r.out != nil {
		if err := r.out.sync(); err != nil {
			return fmt.Errorf("sync merge output: %w", err)
		}
	}

	for key, update := range updates {
		// A Put/Delete during the merge wins over the merged copy.
		if current, ok := b.keyDir[key]; ok && current == update.original {
			b.keyDir[key] = update.merged
			// The copy becomes live only now. Copies that lost to a concurrent
			// write stay counted as dead in the merge output.
			b.statsLocked(update.merged.filePath).markLive(entrySize(len(key), update.merged.valueSize))
		}
	}
	b.removeFileLocked(filePath)
	return nil
}

// copyEntriesToKeep scans one file and appends to the run's output every entry
// keyDir still points at, plus every tombstone that is still needed. It
// returns the keyDir updates to apply once the output is synced.
//
// Any read error, including a corrupted entry (errCorruptEntry), stops the
// scan and fails the merge of this file, so the file is kept. Skipping the
// entry and deleting the file would destroy data keyDir may still point at.
// This matches LevelDB/RocksDB, where compaction fails on a bad checksum and
// leaves its input files alone.
func (r *mergeRun) copyEntriesToKeep(filePath string, file *os.File) (map[string]mergeUpdate, error) {
	updates := make(map[string]mergeUpdate)
	var offset int64
	for {
		entry, size, err := readDataEntry(file, offset)
		if err == io.EOF {
			return updates, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read entry at offset %d: %w", offset, err)
		}

		if entry.deleted {
			// Tombstones aren't in keyDir, so there's nothing to update; just
			// carry the tombstone forward if an older value may still exist.
			if r.tombstoneNeeded(filePath, entry.seq) {
				if _, err := r.append(entry); err != nil {
					return nil, err
				}
			}
			offset += size
			continue
		}

		original := keyDirEntry{
			filePath:        filePath,
			fileEntryOffset: offset,
			valueSize:       uint32(len(entry.value)),
			seq:             entry.seq,
		}

		// Validates whether the key still points to this file or not. Essentially a double-check
		// If it does, only then we end up appending to the merge run output file
		if r.b.keyDirPointsTo(string(entry.key), original) {
			merged, err := r.append(entry)
			if err != nil {
				return nil, err
			}
			fmt.Printf("Updating the entry for key: %s\n", entry.key)
			updates[string(entry.key)] = mergeUpdate{original: original, merged: merged}
		}

		offset += size
	}
}

// keyDirPointsTo reports whether key's keyDir entry is exactly location,
// i.e. whether the entry at that location is the live version of the key.
func (b *BitCask) keyDirPointsTo(key string, location keyDirEntry) bool {
	b.mtx.RLock()
	defer b.mtx.RUnlock()
	current, ok := b.keyDir[key]
	return ok && current == location
}

// tombstoneNeeded reports whether a tombstone (with sequence number seq, found
// in filePath) must be copied into the merge output. Dropping it is only safe
// if no remaining file could hold an older value of its key; otherwise a
// restart would find that old value with nothing saying it was deleted.
//
// We don't track which keys each file holds, so the check is conservative: the
// tombstone is kept while any other file has an entry older than it. Two kinds
// of file are skipped:
//   - the tombstone's own file, which is being merged away.
//   - this run's outputs. They hold tombstones and values that were live when
//     copied. A live value of a key is always newer than any tombstone for
//     that key in the files this run merges (the tombstone would have removed
//     it from keyDir otherwise), so it can't be the "older value" we worry
//     about. That stays true even if the copy later loses a race with a Delete.
//
// A file that failed to merge is still on disk, so it still counts.
func (r *mergeRun) tombstoneNeeded(filePath string, seq uint64) bool {
	b := r.b
	b.mtx.RLock()
	defer b.mtx.RUnlock()
	for path, s := range b.stats {
		if path == filePath || r.outputs[path] || s.totalKeys == 0 {
			continue
		}
		if s.minSeq < seq {
			return true
		}
	}
	return false
}

// append writes entry to the run's output and returns where it now lives. It
// creates the first output file on demand, and starts a new one when the
// current one is full, so a merge that copies nothing creates no files.
func (r *mergeRun) append(entry dataEntry) (keyDirEntry, error) {
	b := r.b
	b.mtx.Lock()
	defer b.mtx.Unlock()

	size := int64(entry.size())

	// Roll over case - new file gets created
	if r.out != nil && r.out.dataOffset+size > b.maxFileSizeBytes {
		fmt.Printf("Merge output %s is full at offset %d, starting a new one\n", r.out.dataPath, r.out.dataOffset)
		err := r.out.finish()
		r.out = nil
		if err != nil {
			return keyDirEntry{}, fmt.Errorf("finish full merge output: %w", err)
		}
	}

	// Roll over case and first time merge happens
	if r.out == nil {
		out, err := b.createMergeSegmentLocked()
		if err != nil {
			return keyDirEntry{}, fmt.Errorf("create merge output: %w", err)
		}
		r.out = out
		r.outputs[out.dataPath] = true
	}

	merged, err := r.out.appendEntry(entry)
	if err != nil {
		return keyDirEntry{}, fmt.Errorf("append merged entry: %w", err)
	}

	// Not live yet: keyDir still points at the original until mergeFile switches
	// it. (A tombstone is never live.)
	b.statsLocked(r.out.dataPath).recordWrite(size, false, entry.seq)
	return merged, nil
}

// finish syncs and closes the hint file of the run's last output file.
func (r *mergeRun) finish() error {
	if r.out == nil {
		return nil
	}
	err := r.out.finish()
	r.out = nil
	return err
}

// removeFileLocked closes and deletes a data file that has been fully merged,
// along with its hint file if it has one. Caller must hold b.mtx.
func (b *BitCask) removeFileLocked(filePath string) {
	if file, ok := b.filePtrs[filePath]; ok {
		file.Close()
		delete(b.filePtrs, filePath)
	}
	delete(b.stats, filePath)
	os.Remove(filePath)
	os.Remove(hintFilePath(filePath)) // no-op for files without one
}

// createMergeSegmentLocked creates a new, empty merge output (N.data + N.hint)
// with the next file number and registers its data file so Get can read from
// it. Caller must hold b.mtx.
func (b *BitCask) createMergeSegmentLocked() (*mergeSegment, error) {
	dataPath := b.dataFilePath(b.takeFileIDLocked())
	hintPath := hintFilePath(dataPath)

	// O_EXCL: the file number is fresh, so the file must not exist yet.
	dataFile, err := os.OpenFile(dataPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0644)
	if err != nil {
		return nil, err
	}
	hintFile, err := os.OpenFile(hintPath, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0644)
	if err != nil {
		dataFile.Close()
		os.Remove(dataPath)
		return nil, err
	}

	// fsync on a file only makes its contents durable, not its name in the
	// directory. Sync the directory too, so a crash can't lose the new file
	// after merge has deleted the old one.
	if err := syncDir(b.fileBasePath); err != nil {
		dataFile.Close()
		hintFile.Close()
		os.Remove(dataPath)
		os.Remove(hintPath)
		return nil, fmt.Errorf("sync directory: %w", err)
	}

	b.filePtrs[dataPath] = dataFile
	return &mergeSegment{
		dataPath: dataPath,
		hintPath: hintPath,
		dataFile: dataFile,
		hintFile: hintFile,
	}, nil
}

// syncDir makes changes to a directory's entries (new files) durable.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (m *mergeSegment) sync() error {
	if err := m.dataFile.Sync(); err != nil {
		return err
	}
	if err := m.hintFile.Sync(); err != nil {
		return err
	}
	return nil
}

// finish makes the segment durable and closes its hint file. The data file
// stays open (it's in filePtrs) because Get reads from it.
func (m *mergeSegment) finish() error {
	if err := m.sync(); err != nil {
		return err
	}
	return m.hintFile.Close()
}

// appendEntry writes entry to the segment's data file and a matching record to
// its hint file, and returns where the entry now lives.
func (m *mergeSegment) appendEntry(entry dataEntry) (keyDirEntry, error) {
	entryBuf := entry.encode()
	if _, err := m.dataFile.WriteAt(entryBuf, m.dataOffset); err != nil {
		return keyDirEntry{}, err
	}

	hint := hintRecord{
		seq:       entry.seq, // merge keeps the original seq
		deleted:   entry.deleted,
		valueSize: uint32(len(entry.value)),
		offset:    m.dataOffset,
		key:       entry.key,
	}
	hintBuf := hint.encode()
	if _, err := m.hintFile.WriteAt(hintBuf, m.hintOffset); err != nil {
		return keyDirEntry{}, err
	}

	location := keyDirEntry{
		filePath:        m.dataPath,
		fileEntryOffset: m.dataOffset,
		valueSize:       hint.valueSize,
		seq:             hint.seq,
	}
	m.dataOffset += int64(len(entryBuf))
	m.hintOffset += int64(len(hintBuf))
	return location, nil
}
