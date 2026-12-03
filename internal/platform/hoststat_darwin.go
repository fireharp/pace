package platform

// macOS memory-exhaustion sensing, beyond kern.memorystatus_level.
//
// kern.memorystatus_level (pace's AvailBytes) counts RAM pages that can be
// reclaimed: free, inactive, speculative, purgeable and file-backed. It does
// not see the compressor or swap. On 2026-11-26 the MacBook showed "Your
// system has run out of application memory" while memorystatus_level still
// read 35% of RAM: about 70G of anonymous memory sat compressed or in swap
// behind those pages. Three sources cover that gap:
//
//   - host_statistics64(HOST_VM_INFO64).total_uncompressed_pages_in_compressor:
//     how much memory the compressor holds, whether its segments are in RAM
//     or in swap (vm_stat's "Pages stored in compressor"). Machine.CompressedBytes.
//   - statfs of the swap volume (dirname of vm.swapfileprefix): swap grows a
//     1 GiB file at a time, so free swap is always near zero; what limits it
//     is the free space on that volume. Machine.SwapDiskFreeBytes.
//   - kqueue EVFILT_MEMORYSTATUS: the kernel's own notes, NOTE_MEMORYSTATUS_LOW_SWAP
//     (no paging space left: the note that makes loginwindow show the
//     dialog) and NOTE_MEMORYSTATUS_PRESSURE_CRITICAL. Kernel critical
//     pressure lasted under a second in that incident, between two
//     samples, so the notes are recorded by time (Machine.LowSwapMS,
//     Machine.KernelCritMS) rather than polled. Registration needs no
//     privilege (measured as an ordinary user on macOS 14.8).
//
// host_statistics64 is a libSystem call, reached without cgo through an
// assembly trampoline (hoststat_darwin.s), as golang.org/x/sys does.

import (
	"encoding/binary"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
	_ "unsafe" // go:linkname

	"golang.org/x/sys/unix"
)

//go:linkname syscall_syscall6 syscall.syscall6
func syscall_syscall6(fn, a1, a2, a3, a4, a5, a6 uintptr) (r1, r2 uintptr, err syscall.Errno)

//go:linkname syscall_rawSyscall syscall.rawSyscall
func syscall_rawSyscall(fn, a1, a2, a3 uintptr) (r1, r2 uintptr, err syscall.Errno)

var libc_mach_host_self_trampoline_addr uintptr

//go:cgo_import_dynamic libc_mach_host_self mach_host_self "/usr/lib/libSystem.B.dylib"

var libc_host_statistics64_trampoline_addr uintptr

//go:cgo_import_dynamic libc_host_statistics64 host_statistics64 "/usr/lib/libSystem.B.dylib"

const (
	hostVMInfo64      = 4   // HOST_VM_INFO64
	vmStatistics64Len = 152 // sizeof(struct vm_statistics64)
	// Offsets in struct vm_statistics64 (mach/vm_statistics.h).
	vmsCompressorPageCount     = 128 // natural_t compressor_page_count
	vmsUncompressedInCompessor = 144 // uint64_t total_uncompressed_pages_in_compressor

	evfiltMemorystatus = -14 // EVFILT_MEMORYSTATUS (sys/event.h, private)
	// NOTE_MEMORYSTATUS_* fflags (sys/event_private.h).
	noteMemPressureCritical = 0x00000004
	noteMemLowSwap          = 0x00000008
)

// vmStats is the part of struct vm_statistics64 pace uses.
type vmStats struct {
	compressorPages   uint64 // pages of RAM the compressor occupies
	uncompressedPages uint64 // pages of data the compressor holds (RAM or swap)
}

// parseVMStatistics64 decodes the fields pace uses from a struct
// vm_statistics64 buffer of n 32-bit words, as host_statistics64 filled it.
func parseVMStatistics64(buf []byte, words uint32) (vmStats, bool) {
	if int(words)*4 < vmStatistics64Len || len(buf) < vmStatistics64Len {
		return vmStats{}, false
	}
	return vmStats{
		compressorPages:   uint64(binary.LittleEndian.Uint32(buf[vmsCompressorPageCount:])),
		uncompressedPages: binary.LittleEndian.Uint64(buf[vmsUncompressedInCompessor:]),
	}, true
}

// compressedBytes converts the compressor's page count to bytes (0 when
// unknown or implausible).
func compressedBytes(st vmStats, pageSize int64) int64 {
	if pageSize <= 0 || st.uncompressedPages > uint64(1<<62)/uint64(pageSize) {
		return 0
	}
	return int64(st.uncompressedPages) * pageSize
}

// hostStats holds what sampling host_statistics64 needs (resolved once).
type hostStats struct {
	host     uintptr // mach_host_self(), a send right kept for the process lifetime
	pageSize int64   // vm.pagesize (16 KiB on Apple silicon, 4 KiB on Intel)
	buf      [vmStatistics64Len]byte
	count    uint32 // in/out word count (a field: no allocation per call)
}

func newHostStats() *hostStats {
	ps, err := unix.SysctlUint32("vm.pagesize")
	if err != nil || ps == 0 {
		return nil
	}
	host, _, _ := syscall_rawSyscall(libc_mach_host_self_trampoline_addr, 0, 0, 0)
	if host == 0 {
		return nil
	}
	return &hostStats{host: host, pageSize: int64(ps)}
}

// compressed returns the bytes the compressor holds, 0 if unknown.
// The caller serialises calls (the buffer is reused).
func (h *hostStats) compressed() int64 {
	if h == nil {
		return 0
	}
	h.count = vmStatistics64Len / 4
	kr, _, _ := syscall_syscall6(libc_host_statistics64_trampoline_addr, h.host, hostVMInfo64,
		uintptr(unsafe.Pointer(&h.buf[0])), uintptr(unsafe.Pointer(&h.count)), 0, 0)
	if kr != 0 {
		return 0
	}
	st, ok := parseVMStatistics64(h.buf[:], h.count)
	if !ok {
		return 0
	}
	return compressedBytes(st, h.pageSize)
}

// swapVolume is the directory that holds the swap files
// (/System/Volumes/VM on current macOS), "" if unknown.
func swapVolume() string {
	p, err := unix.Sysctl("vm.swapfileprefix")
	if err != nil || p == "" || p[0] != '/' {
		return ""
	}
	return filepath.Dir(p)
}

// swapVolumeStat is statfs of the swap volume without allocating per call
// (unix.Statfs converts its path string every time).
type swapVolumeStat struct {
	path *byte // NUL-terminated, nil if unknown
	st   unix.Statfs_t
}

func newSwapVolumeStat(dir string) *swapVolumeStat {
	if dir == "" {
		return nil
	}
	p, err := unix.BytePtrFromString(dir)
	if err != nil {
		return nil
	}
	return &swapVolumeStat{path: p}
}

// free is statfs' free space for unprivileged users (0 if unknown). The
// caller serialises calls.
func (v *swapVolumeStat) free() int64 {
	if v == nil || v.path == nil {
		return 0
	}
	if _, _, e := unix.Syscall(unix.SYS_STATFS64, uintptr(unsafe.Pointer(v.path)), uintptr(unsafe.Pointer(&v.st)), 0); e != 0 {
		return 0
	}
	free := int64(v.st.Bavail) * int64(v.st.Bsize)
	if free < 0 {
		return 0
	}
	return free
}

// memNotes records when the kernel last posted each memorystatus note.
type memNotes struct {
	lowSwapMS atomic.Int64
	critMS    atomic.Int64
}

// record notes the fflags of one EVFILT_MEMORYSTATUS event at nowMS.
func (n *memNotes) record(fflags uint32, nowMS int64) {
	if fflags&noteMemLowSwap != 0 {
		n.lowSwapMS.Store(nowMS)
	}
	if fflags&noteMemPressureCritical != 0 {
		n.critMS.Store(nowMS)
	}
}

// noteCritical records a critical kernel level seen by polling (the note
// may have come before the watcher started, or not at all).
func (n *memNotes) noteCritical(nowMS int64) {
	for {
		old := n.critMS.Load()
		if old >= nowMS || n.critMS.CompareAndSwap(old, nowMS) {
			return
		}
	}
}

// watch registers for the kernel's critical and low-swap notes and records
// them until the kqueue fails. It returns false when registration failed
// (pace then relies on polling kern.memorystatus_vm_pressure_level alone).
func (n *memNotes) watch() bool {
	kq, err := unix.Kqueue()
	if err != nil {
		return false
	}
	ev := unix.Kevent_t{
		Ident:  0,
		Filter: evfiltMemorystatus,
		Flags:  unix.EV_ADD | unix.EV_CLEAR,
		Fflags: noteMemPressureCritical | noteMemLowSwap,
	}
	if _, err := unix.Kevent(kq, []unix.Kevent_t{ev}, nil, nil); err != nil {
		unix.Close(kq)
		return false
	}
	go func() {
		defer unix.Close(kq)
		out := make([]unix.Kevent_t, 4)
		for {
			k, err := unix.Kevent(kq, nil, out, nil)
			if err == unix.EINTR {
				continue
			}
			if err != nil {
				return
			}
			now := time.Now().UnixMilli()
			for i := 0; i < k; i++ {
				if out[i].Filter == evfiltMemorystatus {
					n.record(out[i].Fflags, now)
				}
			}
		}
	}()
	return true
}
