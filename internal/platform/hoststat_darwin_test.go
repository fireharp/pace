package platform

import (
	"encoding/binary"
	"strings"
	"testing"
	"time"
)

// fakeVMStatistics64 is a struct vm_statistics64 as host_statistics64
// fills it: here the MacBook's numbers from vm_stat on 2026-11-26 16:05
// (page size 16 KiB).
func fakeVMStatistics64() []byte {
	b := make([]byte, vmStatistics64Len)
	binary.LittleEndian.PutUint32(b[0:], 33361)    // free_count
	binary.LittleEndian.PutUint32(b[4:], 739578)   // active_count
	binary.LittleEndian.PutUint64(b[120:], 154836) // swapouts
	binary.LittleEndian.PutUint32(b[vmsCompressorPageCount:], 731330)
	binary.LittleEndian.PutUint32(b[140:], 939742) // internal_page_count
	binary.LittleEndian.PutUint64(b[vmsUncompressedInCompessor:], 4793597)
	return b
}

func TestParseVMStatistics64(t *testing.T) {
	b := fakeVMStatistics64()
	st, ok := parseVMStatistics64(b, vmStatistics64Len/4)
	if !ok {
		t.Fatal("not parsed")
	}
	if st.compressorPages != 731330 || st.uncompressedPages != 4793597 {
		t.Fatalf("got %+v", st)
	}
	if got, want := compressedBytes(st, 16384), int64(4793597)*16384; got != want {
		t.Fatalf("compressed = %d, want %d (78.5G, 2.03x a 36G Mac)", got, want)
	}
	// An older kernel that fills fewer words, or a short buffer: unknown.
	if _, ok := parseVMStatistics64(b, vmStatistics64Len/4-2); ok {
		t.Error("short count accepted")
	}
	if _, ok := parseVMStatistics64(b[:100], vmStatistics64Len/4); ok {
		t.Error("short buffer accepted")
	}
	if got := compressedBytes(vmStats{uncompressedPages: 1 << 62}, 16384); got != 0 {
		t.Errorf("overflow not refused: %d", got)
	}
	if got := compressedBytes(st, 0); got != 0 {
		t.Errorf("unknown page size: %d", got)
	}
}

func TestMemNotes(t *testing.T) {
	var n memNotes
	n.record(noteMemPressureCritical, 1000)
	if n.critMS.Load() != 1000 || n.lowSwapMS.Load() != 0 {
		t.Fatalf("critical: crit=%d low=%d", n.critMS.Load(), n.lowSwapMS.Load())
	}
	n.record(noteMemLowSwap, 2000)
	if n.critMS.Load() != 1000 || n.lowSwapMS.Load() != 2000 {
		t.Fatalf("low swap: crit=%d low=%d", n.critMS.Load(), n.lowSwapMS.Load())
	}
	n.record(noteMemLowSwap|noteMemPressureCritical, 3000)
	if n.critMS.Load() != 3000 || n.lowSwapMS.Load() != 3000 {
		t.Fatalf("both: crit=%d low=%d", n.critMS.Load(), n.lowSwapMS.Load())
	}
	n.record(0x1|0x2, 4000) // normal / warn notes are not recorded
	if n.critMS.Load() != 3000 || n.lowSwapMS.Load() != 3000 {
		t.Fatalf("normal/warn recorded: crit=%d low=%d", n.critMS.Load(), n.lowSwapMS.Load())
	}
	n.noteCritical(2500) // a poll never moves the time back
	if n.critMS.Load() != 3000 {
		t.Fatalf("noteCritical moved back to %d", n.critMS.Load())
	}
	n.noteCritical(5000)
	if n.critMS.Load() != 5000 {
		t.Fatalf("noteCritical = %d", n.critMS.Load())
	}
}

// The real sources answer on this Mac (read-only; nothing is allocated).
func TestExhaustionSourcesLive(t *testing.T) {
	b, err := newDarwin()
	if err != nil {
		t.Fatal(err)
	}
	if b.host == nil {
		t.Fatal("host_statistics64 unavailable")
	}
	if !strings.HasPrefix(b.swapDir, "/") {
		t.Fatalf("swap volume %q", b.swapDir)
	}
	m, err := b.SampleMachine(nil)
	if err != nil {
		t.Fatal(err)
	}
	if m.CompressedBytes < 0 || m.CompressedBytes > 64*m.TotalBytes {
		t.Errorf("implausible compressed bytes %d", m.CompressedBytes)
	}
	if m.SwapDiskFreeBytes <= 0 {
		t.Errorf("swap volume free = %d", m.SwapDiskFreeBytes)
	}
	if m.KernelCritMS > time.Now().UnixMilli() || m.LowSwapMS > time.Now().UnixMilli() {
		t.Errorf("note times in the future: %+v", m)
	}
	t.Logf("compressed %d MiB of %d MiB RAM, swap %d/%d MiB, swap volume free %d MiB, kernel level %d",
		m.CompressedBytes>>20, m.TotalBytes>>20, m.SwapUsed>>20, m.SwapTotal>>20, m.SwapDiskFreeBytes>>20, m.KernelLevel)
}

// The kernel accepts the memorystatus note registration from an ordinary
// user (if it did not, pace would rely on polling alone).
func TestMemNotesRegister(t *testing.T) {
	var n memNotes
	if !n.watch() {
		t.Fatal("EVFILT_MEMORYSTATUS registration refused")
	}
}
