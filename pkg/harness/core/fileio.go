package core

import (
	"context"
	"io"
	"os"
)

// OpenRegularFile opens path read-only without blocking on FIFOs and verifies
// that the opened descriptor refers to a regular file (rejecting directories,
// FIFOs, sockets, and device nodes such as /dev/zero).
func OpenRegularFile(path string) (*os.File, os.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	if info.IsDir() {
		return nil, info, ErrIsDirectory
	}
	if !info.Mode().IsRegular() {
		return nil, info, ErrNotRegularFile
	}
	f, err := os.OpenFile(path, os.O_RDONLY|openNonBlockFlag(), 0)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if fi.IsDir() {
		_ = f.Close()
		return nil, fi, ErrIsDirectory
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, fi, ErrNotRegularFile
	}
	return f, fi, nil
}

// ReadRegularFileBounded opens path as a regular file and reads at most maxBytes
// bytes (returning ErrFileTooLarge if the file exceeds maxBytes).
func ReadRegularFileBounded(ctx context.Context, path string, maxBytes int64) ([]byte, os.FileInfo, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
	}
	f, fi, err := OpenRegularFile(path)
	if err != nil {
		return nil, fi, err
	}
	defer f.Close()
	if maxBytes > 0 && fi.Size() > maxBytes {
		return nil, fi, ErrFileTooLarge
	}
	var reader io.Reader = ContextReader{Context: ctx, Reader: f}
	if maxBytes > 0 {
		reader = io.LimitReader(reader, maxBytes+1)
	}
	raw, err := io.ReadAll(reader)
	if err != nil {
		return nil, fi, err
	}
	if maxBytes > 0 && int64(len(raw)) > maxBytes {
		return nil, fi, ErrFileTooLarge
	}
	return raw, fi, nil
}
