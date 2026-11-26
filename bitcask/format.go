package main

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
)

// On-disk formats: data entries and hint records

const dataHeaderSize = 21 // crc(4) + seq(8) + ksz(4) + vsz(4) + flag(1)
const hintHeaderSize = 29 // crc(4) + seq(8) + ksz(4) + vsz(4) + flag(1) + offset(8)

var errCorruptEntry = errors.New("corrupted data entry")
var errCorruptHint = errors.New("corrupted hint record")

// dataEntry is one record in a .data file (a value or a delete tombstone).
// On disk: crc(4) | seq(8) | ksz(4) | vsz(4) | flag(1) | key(ksz) | value(vsz)
// crc covers everything after itself. flag is 1 for a tombstone.
// seq is the write's sequence number: every Put/Delete gets the next one, so a
// higher seq is always a newer write. Merge copies it unchanged.
type dataEntry struct {
	seq     uint64
	deleted bool
	key     []byte
	value   []byte
}

func (e dataEntry) size() int {
	return dataHeaderSize + len(e.key) + len(e.value)
}

// entrySize is the on-disk size of an entry with the given key and value lengths.
func entrySize(keyLen int, valueSize uint32) int64 {
	return int64(dataHeaderSize+keyLen) + int64(valueSize)
}

func (e dataEntry) encode() []byte {
	buf := make([]byte, e.size())
	binary.LittleEndian.PutUint64(buf[4:12], e.seq)
	binary.LittleEndian.PutUint32(buf[12:16], uint32(len(e.key)))
	binary.LittleEndian.PutUint32(buf[16:20], uint32(len(e.value)))
	if e.deleted {
		buf[20] = 1
	}
	copy(buf[dataHeaderSize:], e.key)
	copy(buf[dataHeaderSize+len(e.key):], e.value)
	// CRC goes in last since it covers all the bytes written above.
	binary.LittleEndian.PutUint32(buf[0:4], crc32.ChecksumIEEE(buf[4:]))
	return buf
}

// readDataEntry reads one data entry at the given offset and returns it along
// with its size on disk. Errors follow readHintRecord:
//   - io.EOF: clean end of file, no more entries.
//   - io.ErrUnexpectedEOF: entry was cut short (e.g. crash mid-write).
//   - errCorruptEntry: entry is complete but its CRC doesn't match. The size is
//     still returned so a scanner can skip past it.
func readDataEntry(r io.ReaderAt, at int64) (dataEntry, int64, error) {
	header := make([]byte, dataHeaderSize)

	// Validate whether entries till header are present or not
	if n, err := r.ReadAt(header, at); err != nil {
		if err == io.EOF && n > 0 {
			err = io.ErrUnexpectedEOF // partial header
		}
		return dataEntry{}, 0, err
	}

	keySize := int64(binary.LittleEndian.Uint32(header[12:16]))
	valueSize := int64(binary.LittleEndian.Uint32(header[16:20]))
	size := dataHeaderSize + keySize + valueSize

	buf := make([]byte, size)
	copy(buf, header)
	if size > dataHeaderSize {
		if _, err := r.ReadAt(buf[dataHeaderSize:], at+dataHeaderSize); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF // header present but key/value truncated
			}
			return dataEntry{}, size, err
		}
	}

	if binary.LittleEndian.Uint32(buf[0:4]) != crc32.ChecksumIEEE(buf[4:]) {
		return dataEntry{}, size, errCorruptEntry
	}

	keyEnd := dataHeaderSize + keySize
	return dataEntry{
		seq:     binary.LittleEndian.Uint64(buf[4:12]),
		deleted: buf[20] == 1,
		key:     buf[dataHeaderSize:keyEnd],
		value:   buf[keyEnd:],
	}, size, nil
}

// hintRecord describes one entry of a merged data file: where a key's value
// lives, or that the key was deleted (a tombstone merge had to keep).
// On disk: crc(4) | seq(8) | ksz(4) | vsz(4) | flag(1) | offset(8) | key(ksz)
// crc covers everything after itself (seq..key), same as data entries.
// flag is 1 for a tombstone, like in data entries.
// keySize and crc aren't stored in the struct: len(key) and computed on encode.
type hintRecord struct {
	seq       uint64
	deleted   bool
	valueSize uint32
	offset    int64
	key       []byte
}

func (h hintRecord) size() int {
	return hintHeaderSize + len(h.key)
}

func (h hintRecord) encode() []byte {
	buf := make([]byte, h.size())
	binary.LittleEndian.PutUint64(buf[4:12], h.seq)
	binary.LittleEndian.PutUint32(buf[12:16], uint32(len(h.key)))
	binary.LittleEndian.PutUint32(buf[16:20], h.valueSize)
	if h.deleted {
		buf[20] = 1
	}
	binary.LittleEndian.PutUint64(buf[21:29], uint64(h.offset))
	copy(buf[hintHeaderSize:], h.key)
	binary.LittleEndian.PutUint32(buf[0:4], crc32.ChecksumIEEE(buf[4:]))
	return buf
}

// readHintRecord reads one hint record at the given offset.
//   - io.EOF: clean end of file, no more records.
//   - io.ErrUnexpectedEOF: record was cut short (e.g. crash mid-write).
//   - errCorruptHint: record is complete but its CRC doesn't match.
//
// For the last two, recovery should fall back to scanning the matching .data file.
func readHintRecord(r io.ReaderAt, at int64) (hintRecord, error) {
	header := make([]byte, hintHeaderSize)
	if n, err := r.ReadAt(header, at); err != nil {
		if err == io.EOF && n > 0 {
			err = io.ErrUnexpectedEOF // partial header
		}
		return hintRecord{}, err
	}

	keySize := binary.LittleEndian.Uint32(header[12:16])
	buf := make([]byte, hintHeaderSize+int(keySize))
	copy(buf, header)
	if _, err := r.ReadAt(buf[hintHeaderSize:], at+hintHeaderSize); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF // header present but key truncated
		}
		return hintRecord{}, err
	}

	if binary.LittleEndian.Uint32(buf[0:4]) != crc32.ChecksumIEEE(buf[4:]) {
		return hintRecord{}, errCorruptHint
	}

	return hintRecord{
		seq:       binary.LittleEndian.Uint64(buf[4:12]),
		deleted:   buf[20] == 1,
		valueSize: binary.LittleEndian.Uint32(buf[16:20]),
		offset:    int64(binary.LittleEndian.Uint64(buf[21:29])),
		key:       buf[hintHeaderSize:],
	}, nil
}
