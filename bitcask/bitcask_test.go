package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// newTestBitCask creates a store in a fresh temp dir. Small maxFileSize forces
// file rotation quickly so merge has immutable files to work on.
func newTestBitCask(t *testing.T, maxFileSize int64) (*BitCask, string) {
	t.Helper()
	dir := t.TempDir()
	return openTestBitCask(t, dir, maxFileSize), dir
}

// openTestBitCask opens the store in dir, closing it when the test ends.
func openTestBitCask(t *testing.T, dir string, maxFileSize int64) *BitCask {
	t.Helper()
	b, err := open(dir, maxFileSize)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { b.Close() })
	return b
}

// reopen closes b and opens the same directory again, like a restart.
func reopen(t *testing.T, b *BitCask, dir string, maxFileSize int64) *BitCask {
	t.Helper()
	if err := b.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return openTestBitCask(t, dir, maxFileSize)
}

// mergeEverything turns off the merge thresholds, so Merge compacts every
// immutable file. Tests that check full compaction use it.
func mergeEverything(b *BitCask) {
	b.mergeTriggerFragmentation = 0
	b.mergeTriggerDeadBytes = 0
}

// forceRotate makes the next Put go to a new data file, so a test controls
// exactly which entries end up in which file.
func forceRotate(b *BitCask) {
	b.mtx.Lock()
	defer b.mtx.Unlock()
	b.activeFileID = b.takeFileIDLocked()
	b.currOffset = 0
}

// isMergeOutput reports whether a data file was written by merge: merge output
// is the only kind of data file with a hint file next to it.
func isMergeOutput(t *testing.T, dataPath string) bool {
	t.Helper()
	_, err := os.Stat(hintFilePath(dataPath))
	return err == nil
}

// assertStatsConsistent recomputes every file's stats from scratch (live
// counts from keyDir, totals by scanning the file) and compares them with
// the incrementally maintained b.stats.
func assertStatsConsistent(t *testing.T, b *BitCask) {
	t.Helper()
	b.mtx.RLock()
	defer b.mtx.RUnlock()

	want := make(map[string]*fileStats)
	for path, file := range b.filePtrs {
		s := &fileStats{}
		var offset int64
		for {
			entry, size, err := readDataEntry(file, offset)
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("scan %s @%d: %v", path, offset, err)
			}
			if s.totalKeys == 0 || entry.seq < s.minSeq {
				s.minSeq = entry.seq
			}
			s.totalKeys++
			s.totalBytes += size
			offset += size
		}
		want[path] = s
	}
	for key, e := range b.keyDir {
		want[e.filePath].markLive(entrySize(len(key), e.valueSize))
	}

	for path, w := range want {
		got := b.stats[path]
		if got == nil {
			got = &fileStats{}
		}
		if *got != *w {
			t.Errorf("stats for %s: got %+v, want %+v", filepath.Base(path), *got, *w)
		}
	}
	for path := range b.stats {
		if _, ok := b.filePtrs[path]; !ok {
			t.Errorf("stats kept for removed file %s", filepath.Base(path))
		}
	}
}

func mustPut(t *testing.T, b *BitCask, key, value string) {
	t.Helper()
	if err := b.Put([]byte(key), []byte(value)); err != nil {
		t.Fatalf("Put(%q): %v", key, err)
	}
}

func assertValue(t *testing.T, b *BitCask, key, want string) {
	t.Helper()
	got, err := b.Get([]byte(key))
	if err != nil {
		t.Fatalf("Get(%q): unexpected error: %v", key, err)
	}
	if string(got) != want {
		t.Fatalf("Get(%q) = %q, want %q", key, got, want)
	}
}

func assertMissing(t *testing.T, b *BitCask, key string) {
	t.Helper()
	if v, err := b.Get([]byte(key)); err == nil {
		t.Fatalf("Get(%q) = %q, want error", key, v)
	}
}

// filesBySuffix lists file names in dir ending with suffix.
func filesBySuffix(t *testing.T, dir, suffix string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), suffix) {
			out = append(out, e.Name())
		}
	}
	return out
}

func dirSize(t *testing.T, dir string) int64 {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var total int64
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		total += info.Size()
	}
	return total
}

// ---------- basic operations ----------

func TestPutGet(t *testing.T) {
	b, _ := newTestBitCask(t, 1<<20)
	mustPut(t, b, "hello", "world")
	mustPut(t, b, "foo", "bar")
	assertValue(t, b, "hello", "world")
	assertValue(t, b, "foo", "bar")
}

func TestGetMissingKey(t *testing.T) {
	b, _ := newTestBitCask(t, 1<<20)
	if _, err := b.Get([]byte("nope")); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("Get of missing key: got %v, want ErrKeyNotFound", err)
	}
}

func TestEmptyValue(t *testing.T) {
	b, _ := newTestBitCask(t, 1<<20)
	mustPut(t, b, "k", "")
	assertValue(t, b, "k", "")
}

func TestOverwrite(t *testing.T) {
	b, _ := newTestBitCask(t, 1<<20)
	mustPut(t, b, "k", "v1")
	mustPut(t, b, "k", "v2")
	mustPut(t, b, "k", "a much longer third value")
	assertValue(t, b, "k", "a much longer third value")
}

func TestDelete(t *testing.T) {
	b, _ := newTestBitCask(t, 1<<20)
	mustPut(t, b, "k", "v")
	if err := b.Delete([]byte("k")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Get([]byte("k")); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("Get after Delete: got %v, want ErrKeyNotFound", err)
	}

	// Re-adding after delete works.
	mustPut(t, b, "k", "v2")
	assertValue(t, b, "k", "v2")
}

func TestDeleteMissingKey(t *testing.T) {
	b, _ := newTestBitCask(t, 1<<20)
	if err := b.Delete([]byte("never-existed")); err != nil {
		t.Fatalf("Delete of missing key: %v", err)
	}
}

func TestFileRotation(t *testing.T) {
	b, dir := newTestBitCask(t, 256)
	const n = 200
	for i := range n {
		mustPut(t, b, fmt.Sprintf("key-%d", i), fmt.Sprintf("value-%d", i))
	}
	if got := len(filesBySuffix(t, dir, ".data")); got < 2 {
		t.Fatalf("expected multiple data files after rotation, got %d", got)
	}
	for i := range n {
		assertValue(t, b, fmt.Sprintf("key-%d", i), fmt.Sprintf("value-%d", i))
	}
}

func TestCorruptedEntryDetected(t *testing.T) {
	b, dir := newTestBitCask(t, 1<<20)
	mustPut(t, b, "k", "value")

	// Flip the last byte of the value on disk.
	path := filepath.Join(dir, "1.data")
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	info, _ := f.Stat()
	last := make([]byte, 1)
	f.ReadAt(last, info.Size()-1)
	last[0] ^= 0xff
	f.WriteAt(last, info.Size()-1)
	f.Close()

	assertMissing(t, b, "k")
}

// ---------- hint record ----------

func TestHintRecordRoundTrip(t *testing.T) {
	tests := []hintRecord{
		{seq: 1 << 40, valueSize: 7, offset: 1 << 40, key: []byte("hello")},
		{seq: 9, deleted: true, offset: 123, key: []byte("gone")}, // tombstone
	}
	for _, h := range tests {
		got, err := readHintRecord(bytes.NewReader(h.encode()), 0)
		if err != nil {
			t.Fatal(err)
		}
		if got.seq != h.seq || got.deleted != h.deleted || got.valueSize != h.valueSize ||
			got.offset != h.offset || !bytes.Equal(got.key, h.key) {
			t.Fatalf("round trip mismatch: got %+v, want %+v", got, h)
		}
	}
}

func TestHintRecordErrors(t *testing.T) {
	buf := hintRecord{seq: 1, valueSize: 2, offset: 3, key: []byte("key")}.encode()

	tests := []struct {
		name string
		data []byte
		at   int64
		want error
	}{
		{"clean EOF", buf, int64(len(buf)), io.EOF},
		{"truncated header", buf[:10], 0, io.ErrUnexpectedEOF},
		{"truncated key", buf[:len(buf)-1], 0, io.ErrUnexpectedEOF},
		{"corrupted", func() []byte {
			c := bytes.Clone(buf)
			c[len(c)-1] ^= 0xff
			return c
		}(), 0, errCorruptHint},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readHintRecord(bytes.NewReader(tc.data), tc.at)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

// ---------- data entry ----------

func TestDataEntryRoundTrip(t *testing.T) {
	tests := []dataEntry{
		{seq: 1 << 40, key: []byte("key"), value: []byte("value")},
		{seq: 7, deleted: true, key: []byte("gone")},
		{seq: 1, key: []byte("k"), value: []byte{}},
	}
	for _, want := range tests {
		buf := want.encode()
		got, size, err := readDataEntry(bytes.NewReader(buf), 0)
		if err != nil {
			t.Fatalf("%+v: %v", want, err)
		}
		if size != int64(len(buf)) {
			t.Fatalf("size = %d, want %d", size, len(buf))
		}
		if got.seq != want.seq || got.deleted != want.deleted ||
			!bytes.Equal(got.key, want.key) || !bytes.Equal(got.value, want.value) {
			t.Fatalf("round trip mismatch: got %+v, want %+v", got, want)
		}
	}
}

func TestDataEntryErrors(t *testing.T) {
	buf := dataEntry{seq: 1, key: []byte("key"), value: []byte("value")}.encode()

	tests := []struct {
		name string
		data []byte
		at   int64
		want error
	}{
		{"clean EOF", buf, int64(len(buf)), io.EOF},
		{"truncated header", buf[:10], 0, io.ErrUnexpectedEOF},
		{"truncated value", buf[:len(buf)-1], 0, io.ErrUnexpectedEOF},
		{"corrupted", func() []byte {
			c := bytes.Clone(buf)
			c[len(c)-1] ^= 0xff
			return c
		}(), 0, errCorruptEntry},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := readDataEntry(bytes.NewReader(tc.data), tc.at)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

// A corrupted entry must fail the merge of its file, and the file must be
// kept so nothing keyDir points at is deleted.
func TestMergeKeepsFileWithCorruptedEntry(t *testing.T) {
	b, dir := newTestBitCask(t, 1<<20)
	mergeEverything(b)
	mustPut(t, b, "bad", "value")
	mustPut(t, b, "good", "value")
	// Force a rotation so 1.data becomes immutable and gets merged.
	forceRotate(b)

	// Corrupt the last byte of the first entry's value.
	f, err := os.OpenFile(filepath.Join(dir, "1.data"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	firstSize := dataEntry{key: []byte("bad"), value: []byte("value")}.size()
	f.WriteAt([]byte{0xff}, int64(firstSize-1))
	f.Close()

	if err := b.Merge(); !errors.Is(err, errCorruptEntry) {
		t.Fatalf("Merge: got %v, want errCorruptEntry", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "1.data")); err != nil {
		t.Fatalf("1.data must be kept after a failed merge: %v", err)
	}
	assertValue(t, b, "good", "value")
	if _, err := b.Get([]byte("bad")); !errors.Is(err, errCorruptEntry) {
		t.Fatalf("Get(bad): got %v, want errCorruptEntry", err)
	}
}

// After a merge fails on corruption, later merges must leave that file alone
// instead of copying its good entries into new output again on every run.
func TestMergeDoesNotRetryCorruptedFile(t *testing.T) {
	b, dir := newTestBitCask(t, 1<<20)
	mergeEverything(b)
	mustPut(t, b, "good", "value") // copied before the scan hits the bad entry
	mustPut(t, b, "bad", "value")
	forceRotate(b)

	f, err := os.OpenFile(filepath.Join(dir, "1.data"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	goodSize := dataEntry{key: []byte("good"), value: []byte("value")}.size()
	badSize := dataEntry{key: []byte("bad"), value: []byte("value")}.size()
	f.WriteAt([]byte{0xff}, int64(goodSize+badSize-1))
	f.Close()

	if err := b.Merge(); !errors.Is(err, errCorruptEntry) {
		t.Fatalf("first Merge: got %v, want errCorruptEntry", err)
	}
	// The first run left a dead copy of "good" in its output. The second run
	// should clean that up and not touch 1.data again.
	if err := b.Merge(); err != nil {
		t.Fatalf("second Merge should skip the corrupted file, got %v", err)
	}
	if got := mergeOutputs(t, dir); len(got) != 0 {
		t.Fatalf("no merge output should be left, got %v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "1.data")); err != nil {
		t.Fatalf("1.data must be kept: %v", err)
	}
	assertValue(t, b, "good", "value")
}

// ---------- merge ----------

func TestMergeNothingToDo(t *testing.T) {
	b, dir := newTestBitCask(t, 1<<20)
	before := filesBySuffix(t, dir, ".data") // just the active file Open created
	if err := b.Merge(); err != nil {
		t.Fatal(err)
	}
	if got := filesBySuffix(t, dir, ".data"); len(got) != len(before) {
		t.Fatalf("merge on empty store created files: before %v, after %v", before, got)
	}
}

// Regression: Merge used to register its output file in filePtrs, which made put
// skip opening the active file (len(filePtrs) != 0) and panic on nil.
func TestPutAfterMergeOnFreshStore(t *testing.T) {
	b, _ := newTestBitCask(t, 256)
	mergeEverything(b)
	for i := range 50 {
		mustPut(t, b, fmt.Sprintf("k%d", i), "v")
	}
	if err := b.Merge(); err != nil {
		t.Fatal(err)
	}
	mustPut(t, b, "after", "merge")
	assertValue(t, b, "after", "merge")
}

// writeWorkload writes keys across many files with overwrites and deletes,
// and returns the expected final state (missing keys map to "", deleted=true).
func writeWorkload(t *testing.T, b *BitCask) (live map[string]string, deleted []string) {
	t.Helper()
	live = make(map[string]string)
	const n = 100
	for round := range 3 {
		for i := range n {
			k := fmt.Sprintf("key-%03d", i)
			v := fmt.Sprintf("value-%03d-round-%d", i, round)
			mustPut(t, b, k, v)
			live[k] = v
		}
	}
	for i := 0; i < n; i += 5 {
		k := fmt.Sprintf("key-%03d", i)
		if err := b.Delete([]byte(k)); err != nil {
			t.Fatal(err)
		}
		delete(live, k)
		deleted = append(deleted, k)
	}
	return live, deleted
}

func assertState(t *testing.T, b *BitCask, live map[string]string, deleted []string) {
	t.Helper()
	for k, v := range live {
		assertValue(t, b, k, v)
	}
	for _, k := range deleted {
		assertMissing(t, b, k)
	}
}

func TestMergePreservesDataAndCompacts(t *testing.T) {
	b, dir := newTestBitCask(t, 512)
	mergeEverything(b)
	live, deleted := writeWorkload(t, b)

	sizeBefore := dirSize(t, dir)
	if err := b.Merge(); err != nil {
		t.Fatal(err)
	}
	sizeAfter := dirSize(t, dir)

	assertState(t, b, live, deleted)
	assertStatsConsistent(t, b)

	if sizeAfter >= sizeBefore {
		t.Fatalf("merge did not shrink disk usage: before=%d after=%d", sizeBefore, sizeAfter)
	}

	// Apart from the active file, only merge output should be left.
	b.mtx.RLock()
	active := filepath.Base(b.activeFilePathLocked())
	b.mtx.RUnlock()
	for _, name := range filesBySuffix(t, dir, ".data") {
		if name != active && !isMergeOutput(t, filepath.Join(dir, name)) {
			t.Errorf("immutable data file %s survived merge", name)
		}
	}
	if len(filesBySuffix(t, dir, ".hint")) == 0 {
		t.Fatal("merge produced no hint files")
	}
}

// Every hint record must point to a valid data entry for the same key, and
// every live key that lives in a merge file must have a matching hint record.
func TestMergeHintFilesMatchData(t *testing.T) {
	b, dir := newTestBitCask(t, 512)
	mergeEverything(b)
	writeWorkload(t, b)
	if err := b.Merge(); err != nil {
		t.Fatal(err)
	}

	hinted := make(map[string]keyDirEntry) // dataPath+key -> entry
	for _, hintName := range filesBySuffix(t, dir, ".hint") {
		dataPath := filepath.Join(dir, strings.TrimSuffix(hintName, ".hint")+".data")
		hf, err := os.Open(filepath.Join(dir, hintName))
		if err != nil {
			t.Fatal(err)
		}
		df, err := os.Open(dataPath)
		if err != nil {
			t.Fatal(err)
		}

		var at int64
		for {
			h, err := readHintRecord(hf, at)
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("%s @%d: %v", hintName, at, err)
			}

			entry, _, err := readDataEntry(df, h.offset)
			if err != nil {
				t.Fatalf("hint for %q doesn't point at a valid entry: %v", h.key, err)
			}
			if !bytes.Equal(entry.key, h.key) || entry.seq != h.seq || entry.deleted != h.deleted {
				t.Fatalf("hint %+v doesn't match data entry %+v", h, entry)
			}
			at += int64(h.size())
			if h.deleted {
				continue // tombstones aren't in keyDir
			}

			hinted[dataPath+"\x00"+string(h.key)] = keyDirEntry{
				filePath:        dataPath,
				fileEntryOffset: h.offset,
				valueSize:       h.valueSize,
				seq:             h.seq,
			}
		}
		hf.Close()
		df.Close()
	}

	b.mtx.RLock()
	defer b.mtx.RUnlock()
	for key, entry := range b.keyDir {
		if !isMergeOutput(t, entry.filePath) {
			continue
		}
		h, ok := hinted[entry.filePath+"\x00"+key]
		if !ok {
			t.Errorf("key %q lives in %s but has no hint record", key, entry.filePath)
			continue
		}
		if h.fileEntryOffset != entry.fileEntryOffset || h.valueSize != entry.valueSize ||
			h.seq != entry.seq {
			t.Errorf("key %q: hint %+v != keyDir %+v", key, h, entry)
		}
	}
}

// Every Put/Delete gets the next sequence number. keyDir's seq must equal the
// seq stored in the data entry it points to, and merge must keep it unchanged.
func TestSequenceNumbers(t *testing.T) {
	b, _ := newTestBitCask(t, 256)
	mergeEverything(b)
	for i := range 50 {
		mustPut(t, b, fmt.Sprintf("k%d", i), "v") // seqs 1..50
	}
	if err := b.Delete([]byte("k0")); err != nil { // seq 51
		t.Fatal(err)
	}
	mustPut(t, b, "k1", "v2") // seq 52

	snapshot := func() map[string]uint64 {
		b.mtx.RLock()
		defer b.mtx.RUnlock()
		out := make(map[string]uint64, len(b.keyDir))
		for k, e := range b.keyDir {
			entry, _, err := readDataEntry(b.filePtrs[e.filePath], e.fileEntryOffset)
			if err != nil {
				t.Fatal(err)
			}
			if entry.seq != e.seq {
				t.Fatalf("key %q: keyDir seq %d != on-disk seq %d", k, e.seq, entry.seq)
			}
			out[k] = e.seq
		}
		return out
	}

	before := snapshot()
	if before["k2"] != 3 || before["k1"] != 52 {
		t.Fatalf("seqs: k2=%d (want 3), k1=%d (want 52)", before["k2"], before["k1"])
	}
	if err := b.Merge(); err != nil {
		t.Fatal(err)
	}
	after := snapshot()
	for k, seq := range before {
		if after[k] != seq {
			t.Errorf("key %q: seq changed across merge: %d -> %d", k, seq, after[k])
		}
	}
}

// mergeOutputs lists the data files written by merge, by base name.
func mergeOutputs(t *testing.T, dir string) map[string]int64 {
	t.Helper()
	out := make(map[string]int64)
	for _, name := range filesBySuffix(t, dir, ".data") {
		path := filepath.Join(dir, name)
		if isMergeOutput(t, path) {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			out[name] = info.Size()
		}
	}
	return out
}

// Each merge writes new output files and never appends to an earlier merge's
// output. A merge that has nothing live to copy writes no output at all.
func TestMergeOutputFiles(t *testing.T) {
	b, dir := newTestBitCask(t, 1<<20) // large files; the test rotates by hand

	// Run 1: a fully dead file. Nothing to copy, so no output file.
	for i := range 5 {
		mustPut(t, b, fmt.Sprintf("x%d", i), "v1") // 1.data
	}
	forceRotate(b)
	for i := range 5 {
		mustPut(t, b, fmt.Sprintf("x%d", i), "v2") // 2.data: 1.data is now 100% dead
	}
	forceRotate(b)
	if err := b.Merge(); err != nil {
		t.Fatal(err)
	}
	if got := mergeOutputs(t, dir); len(got) != 0 {
		t.Fatalf("run 1 copied nothing but created output %v", got)
	}

	// Run 2: a partly live file, 3 of 7 entries dead (43%). Its live entries
	// are copied into a new output file. (2.data is fully live and is skipped.)
	for i := range 4 {
		mustPut(t, b, fmt.Sprintf("y%d", i), "v1") // active file
	}
	for i := range 3 {
		mustPut(t, b, fmt.Sprintf("y%d", i), "v2") // same file: y0..y2 v1 now dead
	}
	forceRotate(b)
	if err := b.Merge(); err != nil {
		t.Fatal(err)
	}
	first := mergeOutputs(t, dir)
	if len(first) != 1 {
		t.Fatalf("run 2: want exactly one output file, got %v", first)
	}

	// Run 3: another partly dead file. Its live entries must go to a NEW output
	// file; run 2's output is mostly live, so it's left exactly as it was.
	for i := range 4 {
		mustPut(t, b, fmt.Sprintf("z%d", i), "v1")
	}
	for i := range 3 {
		mustPut(t, b, fmt.Sprintf("z%d", i), "v2")
	}
	forceRotate(b)
	if err := b.Merge(); err != nil {
		t.Fatal(err)
	}
	second := mergeOutputs(t, dir)
	if len(second) != 2 {
		t.Fatalf("run 3: want run 2's output plus a new one, got %v", second)
	}
	for name, size := range first {
		if second[name] != size {
			t.Errorf("run 2's output %s changed size %d -> %d; merge must not append to it", name, size, second[name])
		}
	}

	for i := range 4 {
		want := "v1"
		if i < 3 {
			want = "v2"
		}
		assertValue(t, b, fmt.Sprintf("y%d", i), want)
		assertValue(t, b, fmt.Sprintf("z%d", i), want)
	}
	assertStatsConsistent(t, b)
}

// ---------- tombstones in merge ----------

// tombstonesInMergeOutput counts tombstones for key in merge output files.
func tombstonesInMergeOutput(t *testing.T, dir, key string) int {
	t.Helper()
	n := 0
	for name := range mergeOutputs(t, dir) {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		var offset int64
		for {
			entry, size, err := readDataEntry(f, offset)
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("scan %s: %v", name, err)
			}
			if entry.deleted && string(entry.key) == key {
				n++
			}
			offset += size
		}
		f.Close()
	}
	return n
}

// The README example: 1.data (old value of k) is mostly live and isn't merged,
// 2.data (k's tombstone) is merged. The tombstone must survive in the output,
// or a restart would find k = "v1" in 1.data with nothing saying it was deleted.
func TestMergeKeepsTombstoneWhileOlderFileSurvives(t *testing.T) {
	b, dir := newTestBitCask(t, 1<<20)
	mustPut(t, b, "k", "v1")
	for i := range 9 {
		mustPut(t, b, fmt.Sprintf("stable-%d", i), "v") // 1.data: 1 of 10 will be dead
	}
	forceRotate(b)
	if err := b.Delete([]byte("k")); err != nil { // 2.data: just the tombstone
		t.Fatal(err)
	}
	forceRotate(b)

	if err := b.Merge(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "1.data")); err != nil {
		t.Fatalf("setup: 1.data should not be merged: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "2.data")); !os.IsNotExist(err) {
		t.Fatalf("setup: 2.data should have been merged away, stat err = %v", err)
	}
	if got := tombstonesInMergeOutput(t, dir, "k"); got != 1 {
		t.Fatalf("want k's tombstone carried into the merge output, found %d", got)
	}
	if _, err := b.Get([]byte("k")); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("Get(k): got %v, want ErrKeyNotFound", err)
	}
	assertStatsConsistent(t, b)
}

// When the file with the old value is merged away first (oldest first), no
// older entry remains, so the tombstone can be dropped.
func TestMergeDropsTombstoneWhenNothingOlderRemains(t *testing.T) {
	b, dir := newTestBitCask(t, 1<<20)
	mergeEverything(b)
	mustPut(t, b, "k", "v1")
	mustPut(t, b, "stable", "v") // copied into the merge output, which doesn't count
	forceRotate(b)
	if err := b.Delete([]byte("k")); err != nil {
		t.Fatal(err)
	}
	forceRotate(b)

	if err := b.Merge(); err != nil {
		t.Fatal(err)
	}
	if got := tombstonesInMergeOutput(t, dir, "k"); got != 0 {
		t.Fatalf("tombstone should have been dropped, found %d", got)
	}
	assertValue(t, b, "stable", "v")
	assertStatsConsistent(t, b)
}

// If the file holding the old value fails to merge (here: a corrupted entry),
// it stays on disk, so the tombstone must be kept even though both files were
// picked for this merge.
func TestMergeKeepsTombstoneWhenOlderFileFailsToMerge(t *testing.T) {
	b, dir := newTestBitCask(t, 1<<20)
	mergeEverything(b)
	mustPut(t, b, "bad", "value")
	mustPut(t, b, "k", "v1")
	forceRotate(b)
	if err := b.Delete([]byte("k")); err != nil {
		t.Fatal(err)
	}
	forceRotate(b)

	// Corrupt "bad" so merging 1.data fails and 1.data is kept.
	f, err := os.OpenFile(filepath.Join(dir, "1.data"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteAt([]byte{0xff}, int64(dataEntry{key: []byte("bad"), value: []byte("value")}.size()-1))
	f.Close()

	if err := b.Merge(); !errors.Is(err, errCorruptEntry) {
		t.Fatalf("Merge: got %v, want errCorruptEntry", err)
	}
	if got := tombstonesInMergeOutput(t, dir, "k"); got != 1 {
		t.Fatalf("1.data (with k = v1) survived, so k's tombstone must too; found %d", got)
	}
}

// ---------- merge file selection ----------

func TestFileStatsCounts(t *testing.T) {
	b, _ := newTestBitCask(t, 1<<20)
	mustPut(t, b, "a", "v1")
	mustPut(t, b, "a", "v2") // overwrite: first "a" is dead
	mustPut(t, b, "b", "v")
	if err := b.Delete([]byte("b")); err != nil { // "b" and its tombstone are dead
		t.Fatal(err)
	}

	b.mtx.RLock()
	s := *b.stats[b.fileBasePath+"1.data"]
	b.mtx.RUnlock()
	if s.totalKeys != 4 || s.liveKeys != 1 {
		t.Fatalf("got totalKeys=%d liveKeys=%d, want 4 and 1", s.totalKeys, s.liveKeys)
	}
	if got := s.fragmentation(); got != 0.75 {
		t.Fatalf("fragmentation = %v, want 0.75", got)
	}
	assertStatsConsistent(t, b)
}

func TestMergeOnlyPicksFragmentedFiles(t *testing.T) {
	b, dir := newTestBitCask(t, 1<<20) // large files; the test rotates by hand
	for i := range 10 {
		mustPut(t, b, fmt.Sprintf("stable-%d", i), "v") // 1.data: stays fully live
	}
	forceRotate(b)
	for i := range 10 {
		mustPut(t, b, fmt.Sprintf("churn-%d", i), "v1") // 2.data
	}
	forceRotate(b)
	for i := range 10 {
		mustPut(t, b, fmt.Sprintf("churn-%d", i), "v2") // 3.data: makes 2.data 100% dead
	}

	if err := b.Merge(); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(dir, "1.data")); err != nil {
		t.Errorf("fully live 1.data should not be merged: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "2.data")); !os.IsNotExist(err) {
		t.Errorf("fully dead 2.data should have been merged away, stat err = %v", err)
	}
	for i := range 10 {
		assertValue(t, b, fmt.Sprintf("stable-%d", i), "v")
		assertValue(t, b, fmt.Sprintf("churn-%d", i), "v2")
	}
	assertStatsConsistent(t, b)
}

// A file with few dead keys but one large dead value qualifies by dead bytes.
func TestMergePicksFileWithManyDeadBytes(t *testing.T) {
	b, dir := newTestBitCask(t, 1024) // dead-bytes trigger = 512
	mustPut(t, b, "big", strings.Repeat("x", 600))
	for i := range 9 {
		mustPut(t, b, fmt.Sprintf("small-%d", i), "v")
	}
	forceRotate(b)
	mustPut(t, b, "big", "now small") // 1 of 10 keys dead, but ~620 bytes

	b.mtx.RLock()
	s := *b.stats[b.fileBasePath+"1.data"]
	b.mtx.RUnlock()
	if s.fragmentation() >= b.mergeTriggerFragmentation {
		t.Fatalf("setup: fragmentation %.2f should be below the trigger", s.fragmentation())
	}
	if s.deadBytes() < b.mergeTriggerDeadBytes {
		t.Fatalf("setup: dead bytes %d should reach the trigger %d", s.deadBytes(), b.mergeTriggerDeadBytes)
	}

	if err := b.Merge(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "1.data")); !os.IsNotExist(err) {
		t.Errorf("1.data should have been merged away, stat err = %v", err)
	}
	assertValue(t, b, "big", "now small")
	for i := range 9 {
		assertValue(t, b, fmt.Sprintf("small-%d", i), "v")
	}
	assertStatsConsistent(t, b)
}

func TestMergeSkipsMostlyLiveFiles(t *testing.T) {
	b, dir := newTestBitCask(t, 1<<20)
	for i := range 10 {
		mustPut(t, b, fmt.Sprintf("k%d", i), "v1")
	}
	forceRotate(b)
	for i := range 3 {
		mustPut(t, b, fmt.Sprintf("k%d", i), "v2") // 30% dead: below the 40% trigger
	}

	if err := b.Merge(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "1.data")); err != nil {
		t.Errorf("1.data should be left alone: %v", err)
	}
	if got := filesBySuffix(t, dir, ".hint"); len(got) != 0 {
		t.Errorf("no merge should have happened, but found hint files %v", got)
	}
}

func TestRepeatedMerges(t *testing.T) {
	b, _ := newTestBitCask(t, 512)
	live, deleted := writeWorkload(t, b)

	for round := range 3 {
		if err := b.Merge(); err != nil {
			t.Fatalf("merge %d: %v", round, err)
		}
		assertState(t, b, live, deleted)
		assertStatsConsistent(t, b)

		// Write more between merges so there's new work each time.
		for i := range 30 {
			k := fmt.Sprintf("extra-%d-%d", round, i)
			mustPut(t, b, k, k)
			live[k] = k
		}
	}
	assertState(t, b, live, deleted)
}

// Writers keep updating keys while merges run. Run with -race.
func TestConcurrentWritesDuringMerge(t *testing.T) {
	b, _ := newTestBitCask(t, 512)

	const writers = 4
	const keysPerWriter = 50
	const rounds = 20

	stop := make(chan struct{})
	var mergeWG sync.WaitGroup
	mergeWG.Add(1)
	go func() {
		defer mergeWG.Done()
		for {
			select {
			case <-stop:
				return
			default:
				if err := b.Merge(); err != nil {
					t.Errorf("merge: %v", err)
					return
				}
			}
		}
	}()

	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := range rounds {
				for i := range keysPerWriter {
					k := fmt.Sprintf("w%d-k%d", w, i)
					if err := b.Put([]byte(k), []byte(fmt.Sprintf("r%d", r))); err != nil {
						t.Errorf("Put(%q): %v", k, err)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	mergeWG.Wait()

	// One last merge with no concurrent writers, then check everything.
	if err := b.Merge(); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("r%d", rounds-1)
	for w := range writers {
		for i := range keysPerWriter {
			assertValue(t, b, fmt.Sprintf("w%d-k%d", w, i), want)
		}
	}
	assertStatsConsistent(t, b)
}

func TestBackgroundMerger(t *testing.T) {
	b, dir := newTestBitCask(t, 512)
	mergeEverything(b)
	live, deleted := writeWorkload(t, b)

	// Data files written by Put (not by merge). Only the active one should survive.
	numberedDataFiles := func() int {
		n := 0
		for _, name := range filesBySuffix(t, dir, ".data") {
			if !isMergeOutput(t, filepath.Join(dir, name)) {
				n++
			}
		}
		return n
	}
	if numberedDataFiles() < 2 {
		t.Fatal("workload should have produced immutable data files")
	}

	b.StartMerger(10 * time.Millisecond)
	b.StartMerger(10 * time.Millisecond) // second call must be a no-op

	deadline := time.Now().Add(5 * time.Second)
	for numberedDataFiles() > 1 {
		if time.Now().After(deadline) {
			t.Fatalf("background merger didn't compact files; %d numbered data files remain", numberedDataFiles())
		}
		time.Sleep(10 * time.Millisecond)
	}

	assertState(t, b, live, deleted)
}

// waitUntilRemoved polls until path no longer exists, failing after 5s.
func waitUntilRemoved(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s was not merged away in time", filepath.Base(path))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The timer is set to an hour, so only a wake-up from put can trigger the merge.
func TestMergerWakesWhenFileCrossesThreshold(t *testing.T) {
	b, dir := newTestBitCask(t, 1<<20)
	b.StartMerger(time.Hour)

	for i := range 10 {
		mustPut(t, b, fmt.Sprintf("k%d", i), "v1") // 1.data
	}
	forceRotate(b)
	for i := range 4 {
		mustPut(t, b, fmt.Sprintf("k%d", i), "v2") // 4th overwrite makes 1.data 40% dead
	}

	waitUntilRemoved(t, filepath.Join(dir, "1.data"))
	for i := range 10 {
		want := "v1"
		if i < 4 {
			want = "v2"
		}
		assertValue(t, b, fmt.Sprintf("k%d", i), want)
	}
}

// A file that crosses the threshold while still active can't be merged then;
// the wake-up on rotation makes sure it's merged once it's closed.
func TestMergerWakesOnRotation(t *testing.T) {
	b, dir := newTestBitCask(t, 512)
	b.StartMerger(time.Hour)

	// Keep overwriting 5 keys until a few rotations happen, so older files
	// are almost entirely dead by the time they stop being active.
	for i := range 100 {
		mustPut(t, b, fmt.Sprintf("k%d", i%5), fmt.Sprintf("v%03d", i))
	}

	waitUntilRemoved(t, filepath.Join(dir, "1.data"))
	for k := range 5 {
		assertValue(t, b, fmt.Sprintf("k%d", k), fmt.Sprintf("v%03d", 95+k))
	}
}

func TestCloseIsIdempotentAndStopsMerger(t *testing.T) {
	b, _ := newTestBitCask(t, 512)
	b.StartMerger(time.Millisecond)
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

// ---------- recovery (Open) ----------

func TestReopenRestoresData(t *testing.T) {
	b, dir := newTestBitCask(t, 512)
	live, deleted := writeWorkload(t, b)
	nextSeq := b.nextSeq

	b = reopen(t, b, dir, 512)
	assertState(t, b, live, deleted)
	assertStatsConsistent(t, b)
	if b.nextSeq != nextSeq {
		t.Fatalf("nextSeq after reopen = %d, want %d", b.nextSeq, nextSeq)
	}

	// Writes after a restart land in a new file and survive the next restart.
	mustPut(t, b, "after-restart", "v")
	b = reopen(t, b, dir, 512)
	assertValue(t, b, "after-restart", "v")
	assertState(t, b, live, deleted)
}

func TestReopenAfterMerge(t *testing.T) {
	b, dir := newTestBitCask(t, 512)
	mergeEverything(b)
	live, deleted := writeWorkload(t, b)
	if err := b.Merge(); err != nil {
		t.Fatal(err)
	}
	hints := filesBySuffix(t, dir, ".hint")
	if len(hints) == 0 {
		t.Fatal("merge produced no hint files")
	}

	b = reopen(t, b, dir, 512)
	assertState(t, b, live, deleted)
	assertStatsConsistent(t, b)
	if got := filesBySuffix(t, dir, ".hint"); len(got) != len(hints) {
		t.Fatalf("hint files after reopen: got %v, want %v (good hints must be kept)", got, hints)
	}
}

// Files load in no particular order, and merge output gets higher numbers than
// the data it holds, so a tombstone can be loaded before an older put(k).
func TestReopenDeleteWinsRegardlessOfLoadOrder(t *testing.T) {
	b, dir := newTestBitCask(t, 1<<20)
	mustPut(t, b, "k", "old")
	mustPut(t, b, "x", "kept")
	forceRotate(b)
	if err := b.Delete([]byte("k")); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}

	// Move put(k) to a higher number, so it's loaded after delete(k) in 2.data.
	if err := os.Rename(filepath.Join(dir, "1.data"), filepath.Join(dir, "5.data")); err != nil {
		t.Fatal(err)
	}

	b = openTestBitCask(t, dir, 1<<20)
	assertMissing(t, b, "k")
	assertValue(t, b, "x", "kept")
	assertStatsConsistent(t, b)
	if b.activeFileID != 6 {
		t.Fatalf("active file = %d.data, want 6.data (after the highest existing number)", b.activeFileID)
	}
}

// A crash in the middle of a write leaves a damaged last entry. Open must cut
// it off, keep everything before it, and keep working.
func TestReopenTruncatesTornTail(t *testing.T) {
	full := dataEntry{seq: 99, key: []byte("torn"), value: []byte("value")}.encode()
	badCRC := append([]byte(nil), full...)
	badCRC[0] ^= 0xff

	cases := map[string][]byte{
		"partial header":    full[:10],
		"partial key/value": full[:dataHeaderSize+2],
		"zero-filled tail":  make([]byte, 64),
		"complete, bad CRC": badCRC,
	}
	for name, tail := range cases {
		t.Run(name, func(t *testing.T) {
			b, dir := newTestBitCask(t, 1<<20)
			mustPut(t, b, "a", "1")
			mustPut(t, b, "b", "2")
			if err := b.Close(); err != nil {
				t.Fatal(err)
			}

			path := filepath.Join(dir, "1.data")
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			f.Write(tail)
			f.Close()

			b = openTestBitCask(t, dir, 1<<20)
			assertValue(t, b, "a", "1")
			assertValue(t, b, "b", "2")
			assertMissing(t, b, "torn")
			assertStatsConsistent(t, b) // scans every file, so it fails if the tail is still there
			if after, _ := os.Stat(path); after.Size() != info.Size() {
				t.Fatalf("1.data is %d bytes, want %d (truncated back to the last good entry)", after.Size(), info.Size())
			}

			mustPut(t, b, "c", "3")
			b = reopen(t, b, dir, 1<<20)
			assertValue(t, b, "c", "3")
		})
	}
}

// A crash during merge can leave a hint file that is damaged or doesn't match
// its data file. Open must fall back to scanning the data file.
func TestReopenFallsBackFromBadHint(t *testing.T) {
	cases := map[string]func(t *testing.T, dataPath, hintPath string){
		"truncated hint": func(t *testing.T, _, hintPath string) {
			info, _ := os.Stat(hintPath)
			if err := os.Truncate(hintPath, info.Size()-3); err != nil {
				t.Fatal(err)
			}
		},
		"record missing from the middle": func(t *testing.T, _, hintPath string) {
			// The last record still ends where the data file ends, so only
			// checking the end would accept this hint and lose the key.
			var records []hintRecord
			f, err := os.Open(hintPath)
			if err != nil {
				t.Fatal(err)
			}
			for offset := int64(0); ; {
				h, err := readHintRecord(f, offset)
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				records = append(records, h)
				offset += int64(h.size())
			}
			f.Close()
			if len(records) < 3 {
				t.Fatalf("need at least 3 hint records, got %d", len(records))
			}

			var buf []byte
			for i, h := range records {
				if i != 1 {
					buf = append(buf, h.encode()...)
				}
			}
			if err := os.WriteFile(hintPath, buf, 0644); err != nil {
				t.Fatal(err)
			}
		},
		"data longer than hint": func(t *testing.T, dataPath, _ string) {
			// Data written but its hint record never made it (and the data
			// itself is torn, so the scan has to truncate it too).
			f, err := os.OpenFile(dataPath, os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatal(err)
			}
			f.Write([]byte{1, 2, 3})
			f.Close()
		},
	}
	for name, damage := range cases {
		t.Run(name, func(t *testing.T) {
			b, dir := newTestBitCask(t, 512)
			mergeEverything(b)
			live, deleted := writeWorkload(t, b)
			if err := b.Merge(); err != nil {
				t.Fatal(err)
			}
			if err := b.Close(); err != nil {
				t.Fatal(err)
			}

			hints := filesBySuffix(t, dir, ".hint")
			if len(hints) == 0 {
				t.Fatal("merge produced no hint files")
			}
			hintPath := filepath.Join(dir, hints[0])
			dataPath := strings.TrimSuffix(hintPath, ".hint") + ".data"
			damage(t, dataPath, hintPath)

			b = openTestBitCask(t, dir, 512)
			assertState(t, b, live, deleted)
			assertStatsConsistent(t, b)
			if _, err := os.Stat(hintPath); !os.IsNotExist(err) {
				t.Fatalf("bad hint %s should be deleted, stat err = %v", hints[0], err)
			}
		})
	}
}

// Simulates a crash after merge wrote and synced its output but before it
// deleted the old files: both copies of every entry are on disk.
func TestReopenAfterCrashDuringMerge(t *testing.T) {
	b, dir := newTestBitCask(t, 512)
	mergeEverything(b)
	live, deleted := writeWorkload(t, b)

	// Save the files merge is about to delete.
	saved := make(map[string][]byte)
	for _, name := range filesBySuffix(t, dir, ".data") {
		path := filepath.Join(dir, name)
		if path == b.activeFilePathLocked() {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		saved[path] = data
	}
	if err := b.Merge(); err != nil {
		t.Fatal(err)
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	for path, data := range saved {
		if err := os.WriteFile(path, data, 0644); err != nil {
			t.Fatal(err)
		}
	}

	b = openTestBitCask(t, dir, 512)
	assertState(t, b, live, deleted)
	assertStatsConsistent(t, b)

	// The leftovers are ordinary garbage; the next merge cleans them up.
	mergeEverything(b)
	if err := b.Merge(); err != nil {
		t.Fatal(err)
	}
	for path := range saved {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s should be merged away, stat err = %v", filepath.Base(path), err)
		}
	}
	assertState(t, b, live, deleted)
	assertStatsConsistent(t, b)
}

func TestReopenRemovesEmptyFilesAndOrphanHints(t *testing.T) {
	b, dir := newTestBitCask(t, 1<<20) // creates an empty 1.data
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	// A hint whose data file is gone (crash between the two removes in
	// removeFileLocked).
	orphan := filepath.Join(dir, "7.hint")
	if err := os.WriteFile(orphan, []byte("stale"), 0644); err != nil {
		t.Fatal(err)
	}

	b = openTestBitCask(t, dir, 1<<20)
	if _, err := os.Stat(filepath.Join(dir, "1.data")); !os.IsNotExist(err) {
		t.Errorf("empty 1.data should be removed, stat err = %v", err)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Errorf("orphan 7.hint should be removed, stat err = %v", err)
	}
	mustPut(t, b, "k", "v")
	b = reopen(t, b, dir, 1<<20)
	assertValue(t, b, "k", "v")
}
