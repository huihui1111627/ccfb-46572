package engine

import (
	"os"
	"syscall"
)

// mmappedFile is a read-only memory-mapped file. Mmap keeps scans of tens of
// millions of column values off the GC and lets the OS page cache do the
// caching; cold reads come from disk, hot reads from RAM.
type mmappedFile struct {
	data []byte
	f    *os.File
}

func mmapFile(path string) (*mmappedFile, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	n := int(st.Size())
	if n == 0 {
		return &mmappedFile{data: []byte{}, f: f}, nil
	}
	data, err := syscall.Mmap(int(f.Fd()), 0, n, syscall.PROT_READ, syscall.MAP_PRIVATE)
	if err != nil {
		// fallback: plain read (works everywhere, costs GC/heap)
		data = make([]byte, n)
		if _, err2 := f.ReadAt(data, 0); err2 != nil {
			f.Close()
			return nil, err2
		}
	}
	return &mmappedFile{data: data, f: f}, nil
}

func (m *mmappedFile) close() error {
	var err error
	if m != nil && m.data != nil && len(m.data) > 0 {
		// munmap is a no-op on the plain-read fallback only if we never mapped;
		// Munmap on a heap slice returns an error which we can safely ignore.
		_ = syscall.Munmap(m.data)
	}
	if m.f != nil {
		err = m.f.Close()
	}
	return err
}
