package leveldb

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	goleveldb "github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func wrapManifestEdit(edit []byte) []byte {
	frag := make([]byte, logHeaderSize, logHeaderSize+len(edit))
	binary.LittleEndian.PutUint16(frag[4:], uint16(len(edit)))
	frag[6] = fragFull
	frag = append(frag, edit...)
	binary.LittleEndian.PutUint32(frag, maskedCRC(frag[6:]))
	return frag
}

func TestReadManifestTracksActiveTablesAndLogs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, err := goleveldb.OpenFile(dir, &opt.Options{WriteBuffer: 4 * 1024})
	require.NoError(t, err)
	for i := range 400 {
		require.NoError(t, db.Put(fmt.Appendf(nil, "k-%04d", i), []byte(strings.Repeat("v", 80)), nil))
	}
	require.NoError(t, db.CompactRange(util.Range{}))
	require.NoError(t, db.Close())

	manifest, err := ReadManifest(context.Background(), dir)

	require.NoError(t, err)
	assert.Equal(t, "leveldb.BytewiseComparator", manifest.Comparator)
	assert.NotEmpty(t, manifest.File)
	assert.NotEmpty(t, manifest.Tables)
	assert.Positive(t, manifest.LogNumber)
	assert.Positive(t, manifest.LastSequence)

	for num, info := range manifest.Tables {
		assert.Equal(t, num, info.Number)
		assert.True(t, manifest.IsActiveTable(num))
		assert.NotEmpty(t, info.SmallestUserKey())
		assert.NotEmpty(t, info.LargestUserKey())
		assert.LessOrEqual(t, bytes.Compare(info.SmallestUserKey(), info.LargestUserKey()), 0)
	}
	assert.False(t, manifest.IsActiveTable(999999))
	assert.True(t, manifest.IsActiveLog(manifest.LogNumber))
	assert.True(t, manifest.IsActiveLog(manifest.LogNumber+1))
	assert.False(t, manifest.IsActiveLog(0))
}

func TestReadManifestAppliesDeletionsTrivialMoveAndPrevLogNumber(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var edit []byte
	addStr := func(tag byte, s string) {
		edit = append(edit, tag)
		edit = binary.AppendUvarint(edit, uint64(len(s)))
		edit = append(edit, s...)
	}
	addVarint := func(tag byte, v uint64) {
		edit = append(edit, tag)
		edit = binary.AppendUvarint(edit, v)
	}
	addNewFile := func(level, num, size uint64, smallest, largest string) {
		edit = append(edit, editNewFile)
		edit = binary.AppendUvarint(edit, level)
		edit = binary.AppendUvarint(edit, num)
		edit = binary.AppendUvarint(edit, size)
		sk := append([]byte(smallest), 1, 1, 0, 0, 0, 0, 0, 0)
		lk := append([]byte(largest), 1, 2, 0, 0, 0, 0, 0, 0)
		edit = binary.AppendUvarint(edit, uint64(len(sk)))
		edit = append(edit, sk...)
		edit = binary.AppendUvarint(edit, uint64(len(lk)))
		edit = append(edit, lk...)
	}
	addDeletedFile := func(level, num uint64) {
		edit = append(edit, editDeletedFile)
		edit = binary.AppendUvarint(edit, level)
		edit = binary.AppendUvarint(edit, num)
	}

	addStr(editComparator, "idb_cmp1")
	addVarint(editLogNumber, 10)
	addVarint(editPrevLogNumber, 8)
	addVarint(editNextFileNumber, 12)
	addVarint(editLastSequence, 42)
	addNewFile(0, 5, 100, "a", "f")
	addNewFile(1, 6, 200, "g", "z")
	addDeletedFile(0, 5)
	// Trivial move where NewFile at level 1 appears before DeletedFile at level 0.
	addNewFile(0, 7, 150, "m", "n")
	addNewFile(1, 7, 150, "m", "n")
	addDeletedFile(0, 7)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "CURRENT"), []byte("MANIFEST-000001\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "MANIFEST-000001"), wrapManifestEdit(edit), 0o600))

	manifest, err := ReadManifest(context.Background(), dir)

	require.NoError(t, err)
	assert.Equal(t, "idb_cmp1", manifest.Comparator)
	assert.Equal(t, uint64(10), manifest.LogNumber)
	assert.Equal(t, uint64(8), manifest.PrevLogNumber)
	assert.Equal(t, uint64(12), manifest.NextFileNumber)
	assert.Equal(t, uint64(42), manifest.LastSequence)
	assert.False(t, manifest.IsActiveTable(5), "deleted table is removed")
	assert.True(t, manifest.IsActiveTable(6))
	assert.True(t, manifest.IsActiveTable(7), "trivial-move table stays live at its new level")
	assert.Equal(t, uint64(1), manifest.Tables[7].Level)
	assert.Equal(t, []byte("g"), manifest.Tables[6].SmallestUserKey())
	assert.Equal(t, []byte("z"), manifest.Tables[6].LargestUserKey())
	assert.True(t, manifest.IsActiveLog(8), "prev log number stays active")
	assert.False(t, manifest.IsActiveLog(9))
	assert.True(t, manifest.IsActiveLog(10))
}

// logFragment frames payload as one log fragment of the given type.
func logFragment(fragType byte, payload []byte) []byte {
	frag := make([]byte, logHeaderSize, logHeaderSize+len(payload))
	binary.LittleEndian.PutUint16(frag[4:], uint16(len(payload)))
	frag[6] = fragType
	frag = append(frag, payload...)
	binary.LittleEndian.PutUint32(frag, maskedCRC(frag[6:]))
	return frag
}

// manifestBytes writes a small LevelDB with goleveldb and returns the name and
// bytes of its MANIFEST.
func manifestBytes(t *testing.T) (string, []byte) {
	t.Helper()
	dir := t.TempDir()
	db, err := goleveldb.OpenFile(dir, &opt.Options{WriteBuffer: 4 * 1024})
	require.NoError(t, err)
	for i := range 200 {
		require.NoError(t, db.Put(fmt.Appendf(nil, "k-%04d", i), []byte(strings.Repeat("v", 80)), nil))
	}
	require.NoError(t, db.Close())
	current, err := os.ReadFile(filepath.Join(dir, "CURRENT"))
	require.NoError(t, err)
	name := strings.TrimSpace(string(current))
	require.NoError(t, ValidateManifestName(name))
	// #nosec G703 -- name passed ValidateManifestName, and dir is a test folder.
	data, err := os.ReadFile(filepath.Join(dir, name))
	require.NoError(t, err)
	return name, data
}

func TestParseManifestIgnoresAnEditStillBeingWritten(t *testing.T) {
	t.Parallel()
	name, data := manifestBytes(t)
	want, err := ParseManifest(context.Background(), name, data)
	require.NoError(t, err)
	// A new edit that changes the state when it is complete.
	edit := []byte{editLastSequence, 0xff, 0x7f}
	full := logFragment(fragFull, edit)
	complete, err := ParseManifest(context.Background(), name, slices.Concat(data, full))
	require.NoError(t, err)
	require.Equal(t, uint64(16383), complete.LastSequence)
	require.NotEqual(t, want.LastSequence, complete.LastSequence)

	first := logFragment(fragFirst, edit[:1])
	tails := map[string][]byte{
		"cut-off fragment":                 full[:len(full)-1],
		"first fragment without the last":  first,
		"first fragment, cut-off header":   slices.Concat(first, full[:4]),
		"first fragment, cut-off fragment": slices.Concat(first, logFragment(fragLast, edit[1:])[:logHeaderSize+1]),
	}
	for label, tail := range tails {
		got, err := ParseManifest(context.Background(), name, slices.Concat(data, tail))

		require.NoError(t, err, label)
		assert.Equal(t, want, got, label)
	}
}

func TestParseManifestIgnoresAnEditCutOffInTheNextBlock(t *testing.T) {
	t.Parallel()
	name, data := manifestBytes(t)
	want, err := ParseManifest(context.Background(), name, data)
	require.NoError(t, err)
	require.Less(t, len(data), logBlockSize/2)
	edit := []byte{editLastSequence, 0xff, 0x7f}

	// The first fragment fills the rest of the first block, and the last
	// fragment, in the next block, is cut off.
	firstSize := logBlockSize - len(data) - logHeaderSize
	spanning := slices.Concat(data,
		logFragment(fragFirst, bytes.Repeat([]byte{editLastSequence}, firstSize)),
		logFragment(fragLast, edit)[:logHeaderSize+1])
	require.Greater(t, len(spanning), logBlockSize)

	// A complete edit ends less than a header before the end of the first
	// block, so the writer fills the rest with zeros and starts the next edit
	// in the next block. The filler edit repeats the current last sequence.
	pair := binary.AppendUvarint([]byte{editLastSequence}, want.LastSequence)
	var filler []byte
	for len(data)+logHeaderSize+len(filler)+len(pair) <= logBlockSize-1 {
		filler = append(filler, pair...)
	}
	padded := slices.Concat(data, logFragment(fragFull, filler))
	padding := logBlockSize - len(padded)
	require.Positive(t, padding)
	require.Less(t, padding, logHeaderSize)
	padded = slices.Concat(padded, make([]byte, padding), logFragment(fragFull, edit)[:logHeaderSize+1])

	for label, torn := range map[string][]byte{"fragments across blocks": spanning, "after block padding": padded} {
		got, err := ParseManifest(context.Background(), name, torn)

		require.NoError(t, err, label)
		assert.Equal(t, want, got, label)
	}
}

func TestParseManifestRejectsOtherDamage(t *testing.T) {
	t.Parallel()
	name, data := manifestBytes(t)
	edit := []byte{editLastSequence, 0xff, 0x7f}
	full := logFragment(fragFull, edit)
	cutOff := full[:len(full)-1]
	bad := bytes.Clone(full)
	bad[0] ^= 0xff

	cases := map[string][]byte{
		// A checksum mismatch skips the rest of its block.
		"checksum mismatch in the first record":    append([]byte{data[0] ^ 0xff}, data[1:]...),
		"checksum mismatch, then a cut-off record": slices.Concat(data, bad, cutOff),
		// These keep reading after the damage, so the cut-off record at the
		// end is the second damage entry.
		"orphan last fragment, then a cut-off record": slices.Concat(data, logFragment(fragLast, edit), cutOff),
		"unknown record type, then a cut-off record":  slices.Concat(data, logFragment(9, edit), cutOff),
	}
	for label, input := range cases {
		_, err := ParseManifest(context.Background(), name, input)

		require.ErrorIs(t, err, ErrCorrupt, label)
	}
}

func TestOnlyTornTail(t *testing.T) {
	t.Parallel()
	const size = 100
	tail := logDamage{offset: 90, length: 10, reason: reasonIncompleteTail}
	interrupted := logDamage{offset: 70, length: 20, reason: reasonInterrupted}
	cases := []struct {
		name   string
		damage []logDamage
		want   bool
	}{
		{"no damage", nil, false},
		{"cut-off record at the end", []logDamage{tail}, true},
		{"cut-off record before the end", []logDamage{{offset: 80, length: 10, reason: reasonIncompleteTail}}, false},
		{"other reason at the end", []logDamage{{offset: 90, length: 10, reason: "checksum mismatch"}}, false},
		{"earlier fragments, then the cut-off fragment", []logDamage{interrupted, tail}, true},
		{"gap before the cut-off fragment", []logDamage{{offset: 60, length: 20, reason: reasonInterrupted}, tail}, false},
		{"other damage, then the cut-off record", []logDamage{{offset: 70, length: 20, reason: "unknown record type"}, tail}, false},
		{"three entries", []logDamage{{offset: 50, length: 20, reason: reasonInterrupted}, interrupted, tail}, false},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, onlyTornTail(c.damage, size), c.name)
	}
}

func TestReadManifestErrors(t *testing.T) {
	t.Parallel()
	_, err := ReadManifest(context.Background(), t.TempDir())
	require.ErrorIs(t, err, fs.ErrNotExist)

	// Path traversal, non-MANIFEST names, and non-digit MANIFEST suffixes are rejected.
	for _, target := range []string{"../escape\n", "LOCK\n", "000001.ldb\n", "MANIFEST-\n", "MANIFEST-abc\n", "MANIFEST-1\\2\n"} {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "CURRENT"), []byte(target), 0o600))
		_, err = ReadManifest(context.Background(), dir)
		require.ErrorIs(t, err, ErrCorrupt, target)
		require.NotErrorIs(t, err, fs.ErrNotExist, target)
	}

	// Missing manifest target referenced by CURRENT returns ErrCorrupt, not fs.ErrNotExist.
	dirMissing := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dirMissing, "CURRENT"), []byte("MANIFEST-000099\n"), 0o600))
	_, err = ReadManifest(context.Background(), dirMissing)
	require.ErrorIs(t, err, ErrCorrupt)
	require.NotErrorIs(t, err, fs.ErrNotExist)

	// Corrupt manifest bytes return ErrCorrupt.
	dirCorrupt := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dirCorrupt, "CURRENT"), []byte("MANIFEST-000001\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dirCorrupt, "MANIFEST-000001"), []byte("corrupt"), 0o600))
	_, err = ReadManifest(context.Background(), dirCorrupt)
	require.ErrorIs(t, err, ErrCorrupt)

	// Incomplete manifest missing required fields (e.g. only Comparator) returns ErrCorrupt.
	dirIncomplete := t.TempDir()
	edit := append([]byte{editComparator, 8}, "idb_cmp1"...)
	require.NoError(t, os.WriteFile(filepath.Join(dirIncomplete, "CURRENT"), []byte("MANIFEST-000001\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dirIncomplete, "MANIFEST-000001"), wrapManifestEdit(edit), 0o600))
	_, err = ReadManifest(context.Background(), dirIncomplete)
	require.ErrorIs(t, err, ErrCorrupt)
	assert.Contains(t, err.Error(), "missing required metadata")
}

func TestReadDirOptionsFiltersFilesBlocksAndRecords(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, err := goleveldb.OpenFile(dir, &opt.Options{BlockSize: 128, Compression: opt.SnappyCompression})
	require.NoError(t, err)
	for i := range 200 {
		require.NoError(t, db.Put(fmt.Appendf(nil, "k-%03d", i), []byte(strings.Repeat("x", 40)), nil))
	}
	require.NoError(t, db.CompactRange(util.Range{}))
	require.NoError(t, db.Close())

	// Add an obsolete corrupt table that KeepFile excludes.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "999999.ldb"), []byte("corrupt"), 0o600))

	manifest, err := ReadManifest(context.Background(), dir)
	require.NoError(t, err)

	var blocksSeen, blocksKept atomic.Int64
	wantLo, wantHi := []byte("k-050"), []byte("k-059")
	records, damage, err := ReadDirOptions(context.Background(), dir, slog.New(slog.DiscardHandler), ReadOptions{
		KeepFile: func(number uint64, isLog bool) bool {
			if isLog {
				return manifest.IsActiveLog(number)
			}
			return manifest.IsActiveTable(number)
		},
		KeepBlock: func(prevUserKey, userKey []byte) bool {
			blocksSeen.Add(1)
			if prevUserKey != nil && bytes.Compare(prevUserKey, wantHi) > 0 {
				return false
			}
			if bytes.Compare(wantLo, userKey) > 0 {
				return false
			}
			blocksKept.Add(1)
			return true
		},
		KeepRecord: func(userKey []byte) bool {
			return bytes.Compare(userKey, wantLo) >= 0 && bytes.Compare(userKey, wantHi) <= 0
		},
	})

	require.NoError(t, err)
	assert.Empty(t, damage, "obsolete corrupt table was skipped")
	assert.Positive(t, blocksSeen.Load())
	assert.Less(t, blocksKept.Load(), blocksSeen.Load(), "most blocks were skipped without decompression")
	require.Len(t, records, 10)
	assert.Equal(t, "k-050", string(records[0].UserKey()))
	assert.Equal(t, "k-059", string(records[9].UserKey()))
}

type failingReaderAt struct {
	data      []byte
	failLimit int64
	err       error
}

func (f failingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < f.failLimit {
		return 0, f.err
	}
	return bytes.NewReader(f.data).ReadAt(p, off)
}

func TestParseTableAtPropagatesIOErrorsAndDeduplicatesLdbOverSst(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, err := goleveldb.OpenFile(dir, nil)
	require.NoError(t, err)
	require.NoError(t, db.Put([]byte("k1"), []byte("v1"), nil))
	require.NoError(t, db.CompactRange(util.Range{}))
	require.NoError(t, db.Close())

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var ldbName string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".ldb") {
			ldbName = e.Name()
			break
		}
	}
	require.NotEmpty(t, ldbName)
	tableData, err := os.ReadFile(filepath.Join(dir, ldbName))
	require.NoError(t, err)

	// Non-ErrCorrupt ReadAt I/O error on index/data block propagates directly instead of becoming Damage.
	ioErr := errors.New("simulated disk I/O error")
	_, _, err = parseTableAt(
		context.Background(),
		failingReaderAt{data: tableData, failLimit: int64(len(tableData) - tableFooterSize), err: ioErr},
		int64(len(tableData)),
		ldbName,
		ReadOptions{},
	)
	require.ErrorIs(t, err, ioErr)

	// Duplicate .sst sharing the same file number as .ldb is skipped in favor of .ldb and reported as damage.
	sstName := strings.TrimSuffix(ldbName, ".ldb") + ".sst"
	require.NoError(t, os.WriteFile(filepath.Join(dir, sstName), []byte("stale-sst"), 0o600))
	recs, damage, err := ReadDir(context.Background(), dir, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	assert.NotEmpty(t, recs)
	require.Len(t, damage, 1)
	assert.Equal(t, sstName, damage[0].File)
	assert.Contains(t, damage[0].Reason, "duplicate table file number")

	// ValidateManifestEntries reports missing active log when LogNumber is nonzero.
	m := &Manifest{LogNumber: 10}
	problems := ValidateManifestEntries(m, nil)
	require.Len(t, problems, 1)
	assert.Equal(t, "000010.log", problems[0].File)
	assert.Contains(t, problems[0].Reason, "missing active log")
	assert.Empty(t, ValidateManifestEntries(m, []FileEntry{{Name: "000011.log", Number: 11, IsLog: true}}))
}
