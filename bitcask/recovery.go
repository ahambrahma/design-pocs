package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// Recovery: Open calls loadFromDisk to rebuild keyDir, file stats and the
// counters from the files on disk. Design: README.md, "Recovery".

// recovery is state that only matters while Open loads the files.
type recovery struct {
	b *BitCask
	// deletedSeq is the seq of the newest tombstone seen for each deleted key.
	// Files load in no particular order, so without it an older put(k) loaded
	// after delete(k) would bring k back. A key is in keyDir or here, not both.
	deletedSeq map[string]uint64
	maxSeq     uint64 // highest seq seen, tombstones included
}

// loadFromDisk loads every data file in the directory, then starts a fresh
// active file. Called once by open, before anyone else can use b.
func (b *BitCask) loadFromDisk() error {
	// Nothing else can reach b yet, but holding the locks keeps the rule that
	// *Locked helpers run under mtx (and corruptFiles under mergeMtx).
	b.mergeMtx.Lock()
	defer b.mergeMtx.Unlock()
	b.mtx.Lock()
	defer b.mtx.Unlock()

	ids, err := b.scanDir()
	if err != nil {
		return err
	}

	r := &recovery{b: b, deletedSeq: make(map[string]uint64)}
	for _, id := range ids {
		if err := r.loadFile(b.dataFilePath(id)); err != nil {
			return err
		}
		b.nextFileID = max(b.nextFileID, id+1)
	}

	// Every entry was counted as dead while loading; the ones keyDir ended up
	// pointing at are live.
	for key, e := range b.keyDir {
		b.statsLocked(e.filePath).markLive(entrySize(len(key), e.valueSize))
	}

	// Drop files with no entries: an active file nothing was written to before
	// the restart, or one truncated to nothing. They have no stats, so merge
	// would never pick them up, and a new one would pile up on every restart.
	for path := range b.filePtrs {
		if s, ok := b.stats[path]; !ok || s.totalKeys == 0 {
			b.removeFileLocked(path)
		}
	}

	b.nextSeq = r.maxSeq + 1

	// Always write to a new file rather than appending to an old one, as
	// Riak's Bitcask does: old files stay immutable, and a damaged tail is
	// never written after. The cost is one partly filled file per restart.
	b.activeFileID = b.takeFileIDLocked()
	b.currOffset = 0
	_, _, err = b.activeFileLocked()
	return err
}

// scanDir returns the numbers of the data files in the directory. It also
// deletes hint files whose data file is gone: a crash between the two removes
// in removeFileLocked leaves one behind, and a later file reusing that number
// would otherwise be loaded through the stale hint.
func (b *BitCask) scanDir() ([]int, error) {
	dirEntries, err := os.ReadDir(b.fileBasePath)
	if err != nil {
		return nil, err
	}

	var ids []int
	for _, e := range dirEntries {
		name := e.Name()
		switch {
		case strings.HasSuffix(name, ".data"):
			// Ignore files that aren't ours (not <number>.data).
			if id, err := strconv.Atoi(strings.TrimSuffix(name, ".data")); err == nil {
				ids = append(ids, id)
			}
		case strings.HasSuffix(name, ".hint"):
			hintPath := b.fileBasePath + name
			dataPath := strings.TrimSuffix(hintPath, ".hint") + ".data"
			if _, err := os.Stat(dataPath); errors.Is(err, os.ErrNotExist) {
				if err := os.Remove(hintPath); err != nil {
					return nil, err
				}
			}
		}
	}
	return ids, nil
}

// loadFile opens one data file and loads its entries: from its hint file if it
// has a usable one (only merge output does), otherwise by scanning the data
// file itself.
func (r *recovery) loadFile(dataPath string) error {
	file, err := os.OpenFile(dataPath, os.O_RDWR, 0644)
	if err != nil {
		return err
	}
	r.b.filePtrs[dataPath] = file

	hintPath := hintFilePath(dataPath)
	records, err := readHintFile(hintPath, file)
	if err == nil {
		for _, h := range records {
			r.apply(h.key, h.deleted, keyDirEntry{
				filePath:        dataPath,
				fileEntryOffset: h.offset,
				valueSize:       h.valueSize,
				seq:             h.seq,
			})
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		// The hint is damaged or doesn't match its data file, which means a
		// crash interrupted the merge that wrote it. The data file has every
		// entry the hint describes, so scan that instead, and delete the hint
		// so the next restart doesn't trip over it again.
		fmt.Printf("Ignoring hint file %s: %v\n", hintPath, err)
		if err := os.Remove(hintPath); err != nil {
			return err
		}
	}
	return r.loadDataFile(dataPath, file)
}

// readHintFile reads all records of a hint file. It fails if any record is
// damaged, or if the records don't describe the data file exactly. Merge
// writes one hint record per data entry, in order, so the records must tile
// the data file: each entry starts where the previous one ended, and the last
// one ends where the file ends. This catches a hint cut short by a crash, and
// also a missing, duplicated or misplaced record, which a single total (sum
// of sizes, or end of the last record) can miss when two mistakes cancel out.
//
// Nothing is applied until the whole hint checks out, so a bad hint never
// leaves half its records in keyDir.
func readHintFile(hintPath string, dataFile *os.File) ([]hintRecord, error) {
	f, err := os.Open(hintPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var records []hintRecord
	var hintOffset int64 // where the next hint record starts in the hint file
	var dataOffset int64 // where the next entry must start in the data file
	for {
		h, err := readHintRecord(f, hintOffset)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("hint record at offset %d: %w", hintOffset, err)
		}
		if h.offset != dataOffset {
			return nil, fmt.Errorf("hint record for key %q points at data offset %d, expected %d", h.key, h.offset, dataOffset)
		}
		records = append(records, h)
		hintOffset += int64(h.size())
		dataOffset += entrySize(len(h.key), h.valueSize)
	}

	info, err := dataFile.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() != dataOffset {
		return nil, fmt.Errorf("hint covers %d bytes but the data file has %d", dataOffset, info.Size())
	}
	return records, nil
}

// loadDataFile scans a data file entry by entry. At the first entry that is
// cut short or fails its CRC it truncates the file and stops: that is what a
// crash in the middle of a write leaves at the end of a file. If merge found
// such a tail later, it would fail on that file every time.
//
// This is "point-in-time" recovery, RocksDB's default for its write-ahead log.
// A bit flip in the middle of a file looks the same, so it also loses the
// entries after it.
func (r *recovery) loadDataFile(dataPath string, file *os.File) error {
	var offset int64
	for {
		entry, size, err := readDataEntry(file, offset)
		if err == io.EOF {
			return nil
		}
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, errCorruptEntry) {
			fmt.Printf("Truncating %s at offset %d: %v\n", dataPath, offset, err)
			return file.Truncate(offset)
		}
		if err != nil {
			return err
		}

		r.apply(entry.key, entry.deleted, keyDirEntry{
			filePath:        dataPath,
			fileEntryOffset: offset,
			valueSize:       uint32(len(entry.value)),
			seq:             entry.seq,
		})
		offset += size
	}
}

// apply adds one entry found on disk. It is counted in its file's stats either
// way, but changes keyDir only if it is the newest version of its key seen so
// far: the highest seq wins, whatever order files load in.
//
// An equal seq is the same write found twice, for example a merge copy whose
// original the crash kept from being deleted. The first one found stays.
func (r *recovery) apply(key []byte, deleted bool, loc keyDirEntry) {
	b := r.b
	b.statsLocked(loc.filePath).recordWrite(entrySize(len(key), loc.valueSize), false, loc.seq)
	r.maxSeq = max(r.maxSeq, loc.seq)

	k := string(key)
	newest := r.deletedSeq[k] // 0 if never deleted; real seqs start at 1
	if current, ok := b.keyDir[k]; ok {
		newest = max(newest, current.seq)
	}
	if loc.seq <= newest {
		return
	}

	if deleted {
		delete(b.keyDir, k)
		r.deletedSeq[k] = loc.seq
	} else {
		b.keyDir[k] = loc
		delete(r.deletedSeq, k)
	}
}
