package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
// in-memory state from the files already there (see recovery.go).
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
