package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// ============================================================
// Store: types, construction and shutdown
// ============================================================

type keyDirEntry struct {
	filePath        string
	fileEntryOffset int64
	valueSize       uint32
	seq             uint64 // sequence number of this version; recovery keeps the highest one per key
}

type BitCask struct {
	fileBasePath     string
	currOffset       int64
	filePtrs         map[string]*os.File
	keyDir           map[string]keyDirEntry
	mtx              sync.RWMutex
	maxFileSizeBytes int64
	// Data files are numbered from one counter, shared by the active file and
	// merge output, so a file number never repeats. A higher number does NOT
	// mean newer data: merge writes old entries into new files. Sequence
	// numbers say which write is newer. (Both protected by mtx.)
	activeFileID int // the file Put appends to: <activeFileID>.data
	nextFileID   int // the number the next new data file gets
	// nextSeq is the sequence number the next Put/Delete gets (protected by mtx).
	// Open sets it to the highest seq on disk + 1 (1 for an empty store).
	nextSeq uint64

	// stats has one entry per data file path (protected by mtx).
	stats map[string]*fileStats
	// A file is merged once either threshold is reached (Riak-style triggers).
	mergeTriggerFragmentation float64 // share of dead keys, e.g. 0.4
	mergeTriggerDeadBytes     int64   // dead bytes, e.g. half a file

	// mergeMtx ensures only one merge runs at a time (background or manual).
	// It is always acquired before mtx, never while holding mtx.
	mergeMtx sync.Mutex
	// corruptFiles are files whose merge failed on a corrupted entry. Merge
	// skips them from then on instead of re-copying their entries on every run
	// (protected by mergeMtx). They stay on disk and in stats until repaired.
	corruptFiles map[string]bool

	// merger is the background goroutine started by StartMerger.
	merger struct {
		once sync.Once      // StartMerger starts it at most once
		stop chan struct{}  // Close closes this to ask it to exit
		wg   sync.WaitGroup // Close waits on this until it has exited
		wake chan struct{}  // buffered (1): put signals that a file became worth merging
	}
	closeOnce sync.Once
}

// Open opens the store in dir (creating dir if needed) and rebuilds the
// in-memory state from the files already there. See "Recovery" below.
func Open(dir string) (*BitCask, error) {
	return open(dir, 65536)
}

// open is Open with a configurable file size, so tests can use small files.
func open(dir string, maxFileSizeBytes int64) (*BitCask, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	b := newBitCask(filepath.Clean(dir)+string(os.PathSeparator), maxFileSizeBytes)
	if err := b.loadFromDisk(); err != nil {
		b.Close()
		return nil, fmt.Errorf("recover %s: %w", dir, err)
	}
	return b, nil
}

// newBitCask returns an empty store with nothing loaded and no active file
// yet; open then fills it in. fileBasePath must end with a path separator.
func newBitCask(fileBasePath string, maxFileSizeBytes int64) *BitCask {
	b := &BitCask{
		fileBasePath:     fileBasePath,
		nextFileID:       1,
		nextSeq:          1,
		keyDir:           make(map[string]keyDirEntry),
		currOffset:       0,
		maxFileSizeBytes: maxFileSizeBytes,
		filePtrs:         make(map[string]*os.File),

		stats:                     make(map[string]*fileStats),
		corruptFiles:              make(map[string]bool),
		mergeTriggerFragmentation: 0.4,
		mergeTriggerDeadBytes:     maxFileSizeBytes / 2,
	}
	b.merger.stop = make(chan struct{})
	b.merger.wake = make(chan struct{}, 1)
	return b
}

// Close stops the background merger, waits for any in-flight merge to finish,
// and closes all open files. Safe to call more than once.
func (b *BitCask) Close() error {
	var err error
	b.closeOnce.Do(func() {
		close(b.merger.stop)
		b.merger.wg.Wait()

		b.mergeMtx.Lock() // wait for a manually triggered Merge too
		defer b.mergeMtx.Unlock()
		b.mtx.Lock()
		defer b.mtx.Unlock()

		var errs []error
		for path, f := range b.filePtrs {
			if e := f.Close(); e != nil {
				errs = append(errs, e)
			}
			delete(b.filePtrs, path)
		}
		err = errors.Join(errs...)
	})
	return err
}

// ============================================================
// File stats: live/dead keys and bytes per file (used by merge)
// ============================================================

// fileStats tracks how much of one data file is still in use, so Merge can
// pick only the files worth rewriting (see "Merge design" in README.md).
//
// An entry is live when keyDir points at it. Everything else in the file
// (overwritten values, deleted keys, tombstones) is dead space.
type fileStats struct {
	totalKeys  int64 // entries ever written to the file, tombstones included
	totalBytes int64
	liveKeys   int64 // entries keyDir currently points at
	liveBytes  int64
	minSeq     uint64 // smallest seq in the file; merge uses it to decide if a tombstone is still needed
}

// recordWrite counts an entry appended to the file. live says whether keyDir
// points at it right away (a Put) or not (a tombstone, or a merge copy that
// isn't switched over yet).
func (s *fileStats) recordWrite(size int64, live bool, seq uint64) {
	if s.totalKeys == 0 || seq < s.minSeq {
		s.minSeq = seq
	}
	s.totalKeys++
	s.totalBytes += size
	if live {
		s.markLive(size)
	}
}

func (s *fileStats) markLive(size int64) {
	s.liveKeys++
	s.liveBytes += size
}

func (s *fileStats) markDead(size int64) {
	s.liveKeys--
	s.liveBytes -= size
}

// fragmentation is the share of the file's entries that are dead (0..1).
func (s *fileStats) fragmentation() float64 {
	if s.totalKeys == 0 {
		return 0
	}
	return float64(s.totalKeys-s.liveKeys) / float64(s.totalKeys)
}

func (s *fileStats) deadBytes() int64 {
	return s.totalBytes - s.liveBytes
}

// markDeadLocked records that an entry in filePath is no longer live. If that
// pushes an older (non-active) file over a merge threshold, it wakes the
// background merger, the way LSM trees schedule compaction when a level's score
// crosses 1.0. It fires only on the crossing, so a file that keeps failing to
// merge doesn't cause a merge on every write. The active file is skipped since
// merge can't touch it; put wakes the merger when it rotates instead.
// Caller must hold b.mtx.
func (b *BitCask) markDeadLocked(filePath string, size int64) {
	wasWorthMerging := b.worthMergingLocked(filePath)
	b.statsLocked(filePath).markDead(size)
	if filePath != b.activeFilePathLocked() && !wasWorthMerging && b.worthMergingLocked(filePath) {
		b.wakeMerger()
	}
}

// statsLocked returns the stats for a data file, creating them on first use.
// Caller must hold b.mtx.
func (b *BitCask) statsLocked(filePath string) *fileStats {
	s, ok := b.stats[filePath]
	if !ok {
		s = &fileStats{}
		b.stats[filePath] = s
	}
	return s
}

// ============================================================
// Write path: Put / Delete
// ============================================================

func (b *BitCask) Put(key, value []byte) error {
	return b.put(key, value, false)
}

func (b *BitCask) Delete(key []byte) error {
	return b.put(key, nil, true)
}

// put appends an entry (or a tombstone when deleted is true) to the active
// file and updates keyDir to match.
func (b *BitCask) put(key, value []byte, deleted bool) error {
	keyStr := string(key)

	b.mtx.Lock()
	defer b.mtx.Unlock()

	// The seq is taken under the same lock that updates keyDir, so seq order
	// always matches the order keyDir sees writes in. If two Puts to one key
	// took their seqs outside the lock, the lower seq could win in memory while
	// recovery would pick the higher one.
	entry := dataEntry{
		seq:     b.nextSeq,
		deleted: deleted,
		key:     key,
		value:   value,
	}
	b.nextSeq++
	buf := entry.encode()

	filePath, activeFile, err := b.activeFileLocked()
	if err != nil {
		fmt.Printf("Error occurred while getting the active file: %v\n", err)
		return err
	}

	// Write the contents of the buffer to the current offset of the file
	numBytes, err := activeFile.WriteAt(buf, b.currOffset)
	if err != nil {
		fmt.Printf("Error occurred while writing to file for key: %s: %v\n", keyStr, err)
		return err
	}

	if numBytes != len(buf) {
		fmt.Printf("Incomplete entry written for key: %s\n", keyStr)
		return errors.New("Incomplete entry written")
	}

	// Whatever keyDir pointed at before is now dead; the new entry is live
	// unless it's a tombstone.
	if old, ok := b.keyDir[keyStr]; ok {
		b.markDeadLocked(old.filePath, entrySize(len(key), old.valueSize))
	}
	b.statsLocked(filePath).recordWrite(int64(len(buf)), !deleted, entry.seq)

	if deleted {
		delete(b.keyDir, keyStr)
	} else {
		b.keyDir[keyStr] = keyDirEntry{
			filePath:        filePath,
			fileEntryOffset: b.currOffset,
			valueSize:       uint32(len(value)),
			seq:             entry.seq,
		}
	}

	b.currOffset += int64(len(buf))

	if b.currOffset >= b.maxFileSizeBytes {
		b.activeFileID = b.takeFileIDLocked()
		b.currOffset = 0
		// filePath is no longer active, so merge may now pick it up. (If it
		// crossed a threshold while active, that merge had to skip it.)
		if b.worthMergingLocked(filePath) {
			b.wakeMerger()
		}
		if _, _, err := b.activeFileLocked(); err != nil {
			return err
		}
	}

	return nil
}

// activeFilePathLocked is the path of the data file Put currently appends to.
// Caller must hold b.mtx.
func (b *BitCask) activeFilePathLocked() string {
	return b.dataFilePath(b.activeFileID)
}

// takeFileIDLocked returns a fresh data file number. Caller must hold b.mtx.
func (b *BitCask) takeFileIDLocked() int {
	id := b.nextFileID
	b.nextFileID++
	return id
}

func (b *BitCask) dataFilePath(id int) string {
	return fmt.Sprintf("%s%d.data", b.fileBasePath, id)
}

// hintFilePath is the hint file that goes with a data file. Only merge output
// has one.
func hintFilePath(dataPath string) string {
	return strings.TrimSuffix(dataPath, ".data") + ".hint"
}

// activeFileLocked returns the path and handle of the current active data file,
// opening (and creating if needed) it on first use. Caller must hold b.mtx.
func (b *BitCask) activeFileLocked() (string, *os.File, error) {
	filePath := b.activeFilePathLocked()
	if filePtr, ok := b.filePtrs[filePath]; ok {
		return filePath, filePtr, nil
	}

	filePtr, err := os.OpenFile(filePath, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		fmt.Println("Error occurred while creating filePtr:", err)
		return "", nil, err
	}
	b.filePtrs[filePath] = filePtr
	return filePath, filePtr, nil
}

// ============================================================
// Read path: Get
// ============================================================

// ErrKeyNotFound is returned by Get when the key doesn't exist or was deleted.
// Callers check for it with errors.Is(err, ErrKeyNotFound).
var ErrKeyNotFound = errors.New("key not found")

// errIndexCorrupted means keyDir points at an entry that can't be the live
// value for the key. It indicates a bug, not a missing key.
var errIndexCorrupted = errors.New("keyDir points at the wrong entry")

func (b *BitCask) Get(key []byte) ([]byte, error) {
	b.mtx.RLock()
	location, ok := b.keyDir[string(key)]
	if !ok {
		b.mtx.RUnlock()
		return nil, ErrKeyNotFound
	}
	// Read while still holding the lock so Merge can't close the file under us.
	entry, _, err := readDataEntry(b.filePtrs[location.filePath], location.fileEntryOffset)
	b.mtx.RUnlock()

	if err != nil {
		return nil, err
	}
	// keyDir never points at another key's entry or at a tombstone (put removes
	// deleted keys), so either case means the index itself is wrong.
	if !bytes.Equal(entry.key, key) {
		return nil, fmt.Errorf("%w: found key %q", errIndexCorrupted, entry.key)
	}
	if entry.deleted {
		return nil, fmt.Errorf("%w: entry is a tombstone", errIndexCorrupted)
	}

	return entry.value, nil
}

// ============================================================
// Recovery: rebuild keyDir, stats and counters from the files on disk
// ============================================================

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
