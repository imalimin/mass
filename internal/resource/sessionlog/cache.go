package sessionlog

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"hash/crc64"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/imalimin/mass/internal/domain/storage"
)

const cacheCheckTimeout = 2 * time.Second

var cacheCRC = crc64.MakeTable(crc64.ECMA)

type ReadResult struct {
	Records       []json.RawMessage
	Downloaded    bool
	VerifiedLocal bool
}

type checksummedBlobStore interface {
	ObjectChecksum(context.Context, string) (int64, uint64, bool, error)
}

// ReadLatest uses a verified local copy, or reads TOS using the request's remaining budget.
// If TOS could not verify a local copy, a sufficiently recent local log can recover a failed GET.
func (s *Store) ReadLatest(ctx context.Context, space, session string, version int64) (ReadResult, error) {
	local, key, err := s.paths(space, session)
	if err != nil {
		return ReadResult{}, err
	}
	file, localErr := os.Open(local)
	checked := false
	if localErr == nil {
		defer file.Close()
		if version == 0 {
			records, err := read(ctx, file)
			return ReadResult{Records: records}, err
		}
		var records []json.RawMessage
		records, checked = s.checkedLocal(ctx, key, file)
		if records != nil {
			return ReadResult{Records: records, VerifiedLocal: true}, nil
		}
	} else if version == 0 && !errors.Is(localErr, os.ErrNotExist) {
		return ReadResult{}, localErr
	}
	records, err := s.ReadRemote(ctx, space, session)
	if err == nil {
		return ReadResult{Records: records, Downloaded: true}, nil
	}
	if file != nil && !checked {
		if _, seekErr := file.Seek(0, io.SeekStart); seekErr == nil {
			if records, readErr := read(ctx, file); readErr == nil && int64(len(records)) >= version {
				return ReadResult{Records: records}, nil
			}
		}
	}
	return ReadResult{}, err
}

func (s *Store) checkedLocal(ctx context.Context, key string, file *os.File) ([]json.RawMessage, bool) {
	remote, ok := s.Blobs.(checksummedBlobStore)
	if !ok {
		return nil, false
	}
	info, err := file.Stat()
	if err != nil {
		return nil, false
	}
	checkCtx, cancel := context.WithTimeout(ctx, cacheCheckTimeout)
	size, crc, available, err := remote.ObjectChecksum(checkCtx, key)
	cancel()
	if err != nil || !available {
		return nil, false
	}
	if info.Size() != size {
		return nil, true
	}
	hash := crc64.New(cacheCRC)
	records, err := read(ctx, io.TeeReader(file, hash))
	if err != nil || hash.Sum64() != crc {
		return nil, true
	}
	return records, true
}

// CacheDownload installs a replayed remote log at the normal local write path.
// An existing file must be an exact prefix so a local pending append is preserved.
func (s *Store) CacheDownload(ctx context.Context, space, session string, records []json.RawMessage) error {
	local, _, err := s.paths(space, session)
	if err != nil {
		return err
	}
	file, err := os.Open(local)
	switch {
	case err == nil:
		reader := bufio.NewReader(storage.ContextReader{Context: ctx, Reader: file})
		complete, compareErr := compareLocalPrefix(reader, records)
		_ = file.Close()
		if compareErr != nil || complete {
			return compareErr
		}
	case !errors.Is(err, os.ErrNotExist):
		return err
	}
	if err := os.MkdirAll(filepath.Dir(local), 0700); err != nil {
		return err
	}
	return materializeLocal(ctx, local, records, nil)
}

func compareLocalPrefix(local *bufio.Reader, records []json.RawMessage) (bool, error) {
	for _, record := range records {
		line, err := local.ReadBytes('\n')
		if err == io.EOF && len(line) == 0 {
			return false, nil
		}
		if err != nil && err != io.EOF {
			return false, err
		}
		if err == io.EOF || !bytes.Equal(line[:len(line)-1], record) {
			return false, storage.ErrConflict
		}
	}
	_, err := local.Peek(1)
	switch err {
	case io.EOF:
		return true, nil
	case nil:
		return false, storage.ErrConflict
	default:
		return false, err
	}
}
