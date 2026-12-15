// Copyright 2015 - 2017 Ka-Hing Cheung
// Copyright 2021 Yandex LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package core

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/yandex-cloud/geesefs/core/cfg"
)

type FileHandle struct {
	inode                   *Inode
	lastReadEnd             uint64
	seqReadSize             uint64
	lastReadCount           uint64
	lastReadTotal           uint64
	lastReadSizes           []uint64
	lastReadIdx             int
	externalPageHitLogCount uint64
	externalFDLogCount      uint64
	externalPrefetchMu      sync.Mutex
	externalPrefetchHash    string
	externalPrefetchNext    uint64
	externalReadHash        string
	externalReadHighWater   uint64
	lazyReadMu              sync.Mutex
	lazyReadStage           *lazyReadStage
	lazyReadDisabled        bool
	// dirty is set once this handle created the inode or wrote through it.
	// Only such handles take part in fsync-on-close.
	dirty          int32
	pageCacheReady *atomic.Bool
}

// On Linux and MacOS, IOV_MAX = 1024
const IOV_MAX = 1024
const READ_BUF_SIZE = 128 * 1024
const MAX_FLUSH_PRIORITY = 3

var (
	errContentNotFound          = errors.New("content not found")
	errExternalCacheUnavailable = errors.New("external cache unavailable")
	errExternalCacheTimeout     = errors.New("external cache read timed out")
	errReadLoadingStalled       = errors.New("read loading stalled")
	errReadIdentityChanged      = fmt.Errorf("read identity changed: %w", syscall.EBUSY)
)

// stagedReadAfterAddLoadingHook is nil in production. Tests use it to make
// staged-read races deterministic.
var stagedReadAfterAddLoadingHook func()

func isExternalCacheMiss(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, errContentNotFound) ||
		strings.Contains(err.Error(), "content not found") ||
		strings.Contains(err.Error(), "content cache miss")
}

func isExternalCacheUnavailable(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, errExternalCacheUnavailable) ||
		errors.Is(err, errExternalCacheTimeout) ||
		strings.Contains(err.Error(), "selected cache host unavailable") ||
		strings.Contains(err.Error(), "content cache unavailable")
}

type multipartPartSource struct {
	body       io.ReadSeeker
	file       *os.File
	path       string
	removePath bool
}

func (s *multipartPartSource) Close() error {
	var err error
	if s.file != nil {
		err = s.file.Close()
		s.file = nil
	}
	if s.path != "" && s.removePath {
		if removeErr := os.Remove(s.path); removeErr != nil && err == nil && !os.IsNotExist(removeErr) {
			err = removeErr
		}
	}
	return err
}

func (s *multipartPartSource) KeepPathForHash() string {
	s.removePath = false
	return s.path
}

// NewFileHandle returns a new file handle for the given `inode`
func NewFileHandle(inode *Inode) *FileHandle {
	fh := &FileHandle{inode: inode}
	if inode.fs.flags.SmallReadCount > 1 {
		fh.lastReadSizes = make([]uint64, inode.fs.flags.SmallReadCount-1)
	}
	return fh
}

func (fs *Goofys) partNum(offset uint64) uint64 {
	n := uint64(0)
	start := uint64(0)
	for _, s := range fs.flags.PartSizes {
		p := (offset - start) / s.PartSize
		if p < s.PartCount {
			return n + p
		}
		start += s.PartSize * s.PartCount
		n += s.PartCount
	}
	if offset == start {
		// Sometimes we use partNum() to calculate total part count from end offset - allow it
		return n
	}
	panic(fmt.Sprintf(
		"Offset too large: %v, max supported file size with current part size configuration is %v",
		offset, start,
	))
}

func (fs *Goofys) partRange(num uint64) (offset uint64, size uint64) {
	n := uint64(0)
	start := uint64(0)
	for _, s := range fs.flags.PartSizes {
		if num < n+s.PartCount {
			return start + (num-n)*s.PartSize, s.PartSize
		}
		start += s.PartSize * s.PartCount
		n += s.PartCount
	}
	panic(fmt.Sprintf("Part number too large: %v", num))
}

func (fs *Goofys) getMaxFileSize() (size uint64) {
	for _, s := range fs.flags.PartSizes {
		size += s.PartSize * s.PartCount
	}
	return size
}

func (inode *Inode) ResizeUnlocked(newSize uint64, finalizeFlushed bool) {
	var allocated int64
	// Truncate or extend
	inode.checkPauseWriters()
	if inode.Attributes.Size > newSize {
		// Truncate - remove extra buffers
		for inode.IsRangeLocked(newSize, inode.Attributes.Size-newSize, true) ||
			inode.buffers.AnyFlushed(newSize, inode.Attributes.Size-newSize) {
			// We can't remove already flushed parts from the server :-(
			// And S3 (at least Ceph and Yandex, even though not Amazon) requires
			// to use ALL uploaded parts when completing the upload
			// So... we have to first finish the upload to be able to truncate it
			inode.pauseWriters++
			inode.mu.Unlock()
			inode.SyncFile()
			inode.mu.Lock()
			inode.pauseWriters--
			if inode.readCond != nil {
				inode.readCond.Broadcast()
			}
		}
		allocated = inode.buffers.RemoveRange(newSize, inode.Attributes.Size-newSize, nil)
	} else if inode.Attributes.Size < newSize {
		// Zero fill extended region
		_, allocated = inode.buffers.ZeroRange(inode.Attributes.Size, newSize-inode.Attributes.Size)
	}
	inode.fs.bufferPool.Use(allocated, true)
	inode.Attributes.Size = newSize
	if newSize == 0 {
		inode.stagedBypassed = false
	}
}

// ResizeStagedUnlocked updates a file whose authoritative local generation is
// already held by StagedFile. Extending that file with the regular buffered
// resize path would add dirty zero buffers alongside the staged generation.
// The next write would then bypass staging, while fsync-on-close would still
// upload the preallocated (zero-filled) staged file.
//
// LOCKS_REQUIRED(inode.mu)
func (inode *Inode) ResizeStagedUnlocked(newSize uint64) {
	inode.checkPauseWriters()
	if inode.Attributes.Size > newSize {
		allocated := inode.buffers.RemoveRange(newSize, inode.Attributes.Size-newSize, nil)
		inode.fs.bufferPool.Use(allocated, true)
	}
	inode.Attributes.Size = newSize
	if newSize == 0 {
		inode.stagedBypassed = false
	}
}

func (inode *Inode) checkPauseWriters() {
	for inode.pauseWriters > 0 {
		if inode.readCond == nil {
			inode.readCond = sync.NewCond(&inode.mu)
		}
		inode.readCond.Wait()
	}
}

func (inode *Inode) checkPauseWritersInterruptible() bool {
	if inode.pauseWriters > 0 {
		// Don't wait - return false to indicate we should yield to readers
		return false
	}
	return true
}

func (fh *FileHandle) getOrCreateStagedFile() (err error) {
	fh.inode.mu.Lock()
	defer fh.inode.mu.Unlock()
	return fh.getOrCreateStagedFileLocked()
}

// LOCKS_REQUIRED(fh.inode.mu)
func (fh *FileHandle) getOrCreateStagedFileLocked() (err error) {
	if fh.inode.StagedFile != nil {
		return nil
	}

	parentDir := filepath.Join(fh.inode.fs.flags.StagedWritePath, filepath.Dir(fh.inode.FullName()))
	if err := os.MkdirAll(parentDir, fh.inode.fs.flags.DirMode); err != nil {
		return err
	}

	stagingFD, err := os.CreateTemp(parentDir, ".geesefs-staged-*")
	if err != nil {
		return err
	}
	if err := stagingFD.Chmod(fh.inode.fs.flags.FileMode); err != nil {
		stagingFD.Close()
		_ = os.Remove(stagingFD.Name())
		return err
	}

	fh.inode.StagedFile = &StagedFile{
		FH:          fh,
		FD:          stagingFD,
		lastWriteAt: time.Now(),
		lastReadAt:  time.Now(),
		shouldFlush: false,
		flushing:    false,
		debounce:    fh.inode.fs.flags.StagedWriteDebounce,
	}

	fh.inode.fs.stagedFiles.Store(fh.inode.Id, fh.inode)
	return nil
}

func (fh *FileHandle) prepareStagedWrite(offset int64, size int) (bool, error) {
	if offset < 0 {
		return false, syscall.EINVAL
	}
	end := uint64(offset) + uint64(size)
	if end > fh.inode.fs.getMaxFileSize() {
		return false, syscall.EFBIG
	}

	fh.inode.mu.Lock()
	defer fh.inode.mu.Unlock()
	if fh.inode.CacheState == ST_DELETED || fh.inode.CacheState == ST_DEAD {
		return false, syscall.ENOENT
	}
	if fh.inode.StagedFile != nil {
		return true, nil
	}
	if fh.inode.stagedBypassed || fh.inode.buffers.AnyUnclean() {
		fh.inode.stagedBypassed = true
		return false, nil
	}

	fullReplacement := offset == 0 && end >= fh.inode.Attributes.Size
	if fh.inode.CacheState != ST_CREATED && fh.inode.Attributes.Size != 0 && !fullReplacement {
		// A fresh staged file has no copy of an existing object's untouched
		// ranges. Keep partial updates on the buffered path, which can preserve
		// those ranges with multipart copy/patch operations.
		fh.inode.stagedBypassed = true
		return false, nil
	}
	if err := fh.getOrCreateStagedFileLocked(); err != nil {
		return false, err
	}
	return true, nil
}

func (fh *FileHandle) WriteFileStaged(offset int64, data []byte) (err error) {
	fh.inode.logFuse("WriteFileStaged", offset, len(data))

	end := uint64(offset) + uint64(len(data))
	if end > fh.inode.fs.getMaxFileSize() {
		// File offset too large
		log.Warnf(
			"Maximum file size exceeded when writing %v bytes at offset %v to %v",
			len(data), offset, fh.inode.FullName(),
		)
		return syscall.EFBIG
	}

	if fh.inode.fs.flags.StagedWriteModeEnabled {
		err = fh.getOrCreateStagedFile()
		if err != nil {
			return err
		}
	}

	fh.inode.mu.Lock()
	if fh.inode.CacheState == ST_DELETED || fh.inode.CacheState == ST_DEAD {
		fh.inode.mu.Unlock()
		return syscall.ENOENT
	}
	defer fh.inode.mu.Unlock()

	stagedFile := fh.inode.StagedFile
	if stagedFile == nil {
		return syscall.EAGAIN
	}
	stagedFile.mu.Lock()
	if stagedFile.FD == nil || stagedFile.cleanupPending {
		stagedFile.mu.Unlock()
		return syscall.EAGAIN
	}
	_, err = stagedFile.FD.WriteAt(data, offset)
	if err != nil {
		stagedFile.mu.Unlock()
		return err
	}
	stagedFile.generation++
	stagedFile.awaitingRemoteRename = false
	stagedFile.shouldFlush = true
	stagedFile.lastWriteAt = time.Now()
	stagedFile.mu.Unlock()

	fh.inode.checkPauseWriters()
	if fh.inode.Attributes.Size < end {
		fh.inode.Attributes.Size = end
	}

	fh.inode.lastWriteEnd = end
	if fh.inode.CacheState == ST_CACHED {
		fh.inode.SetCacheState(ST_MODIFIED)
	}

	return
}

func (fh *FileHandle) WriteFile(offset int64, data []byte, copyData bool) (err error) {
	fh.inode.logFuse("WriteFile", offset, len(data))

	end := uint64(offset) + uint64(len(data))

	if end > fh.inode.fs.getMaxFileSize() {
		// File offset too large
		log.Warnf(
			"Maximum file size exceeded when writing %v bytes at offset %v to %v",
			len(data), offset, fh.inode.FullName(),
		)
		return syscall.EFBIG
	}

	// Try to reserve space without the inode lock
	if fh.inode.fs.flags.UseEnomem {
		err = fh.inode.fs.bufferPool.Use(int64(len(data)), false)
		if err != nil {
			return err
		}
	}

	fh.inode.mu.Lock()

	if fh.inode.CacheState == ST_DELETED || fh.inode.CacheState == ST_DEAD {
		// Oops, it's a deleted file. We don't support changing invisible files
		if fh.inode.fs.flags.UseEnomem {
			fh.inode.fs.bufferPool.Use(-int64(len(data)), false)
		}
		fh.inode.mu.Unlock()
		return syscall.ENOENT
	}

	fh.inode.checkPauseWriters()

	if fh.inode.Attributes.Size < end {
		// Extend and zero fill
		fh.inode.ResizeUnlocked(end, false)
	}

	allocated := fh.inode.buffers.Add(uint64(offset), data, BUF_DIRTY, copyData)
	atomic.StoreUint64(&fh.inode.fs.hasNewWrites, 1)

	fh.inode.lastWriteEnd = end
	if fh.inode.CacheState == ST_CACHED {
		fh.inode.SetCacheState(ST_MODIFIED)
	}

	// FIXME: Don't activate the flusher immediately for small writes
	fh.inode.fs.WakeupFlusher()
	fh.inode.Attributes.Mtime = time.Now()
	fh.inode.Attributes.Ctime = fh.inode.Attributes.Mtime
	if fh.inode.fs.flags.EnableMtime && fh.inode.userMetadata != nil &&
		fh.inode.userMetadata[fh.inode.fs.flags.MtimeAttr] != nil {
		delete(fh.inode.userMetadata, fh.inode.fs.flags.MtimeAttr)
		fh.inode.userMetadataDirty = 2
	}

	fh.inode.mu.Unlock()

	// Correct memory usage
	if !fh.inode.fs.flags.UseEnomem {
		fh.inode.fs.bufferPool.Use(allocated, true)
	} else if allocated != int64(len(data)) {
		err = fh.inode.fs.bufferPool.Use(allocated-int64(len(data)), true)
	}

	return
}

func (inode *Inode) OpenCacheFD() error {
	fs := inode.fs
	if inode.DiskCacheFD == nil {
		cacheFileName := fs.flags.CachePath + "/" + inode.FullName()
		os.MkdirAll(path.Dir(cacheFileName), fs.flags.CacheFileMode|((fs.flags.CacheFileMode&0777)>>2))
		var err error
		inode.DiskCacheFD, err = os.OpenFile(cacheFileName, os.O_RDWR|os.O_CREATE, fs.flags.CacheFileMode)
		if err != nil {
			log.Errorf("Couldn't open %v: %v", cacheFileName, err)
			return err
		} else {
			inode.OnDisk = true
			fs.diskFdQueue.InsertFD(inode)
		}
	} else {
		// LRU
		fs.diskFdQueue.UseFD(inode)
	}
	return nil
}

// missesBytesPastObject reports whether a request ending at end needs bytes
// that are in none of the inode's buffers (uncached), while the object is too
// short to hold them. With no staged file either, no read can ever produce
// those bytes. Callers return ERANGE, which is what the object store answers
// to a read past the end of the object, so that the local view is dropped
// instead of every read and every flush failing forever. Uncached readahead
// past the object is not part of the request and does not count.
//
// LOCKS_REQUIRED(inode.mu)
func (inode *Inode) missesBytesPastObject(uncached []Range, end uint64) bool {
	for _, rr := range uncached {
		start := MaxUInt64(rr.Start, inode.knownSize)
		stop := MinUInt64(rr.End, end)
		if start < stop {
			s3Log.Warnf("Conflict detected (inode %v): bytes %v-%v of %v are not cached and the object has only %v bytes",
				inode.Id, start, stop, inode.FullName(), inode.knownSize)
			return true
		}
	}
	return false
}

func (inode *Inode) loadFromServer(readRanges []Range, readAheadSize uint64, ignoreMemoryLimit bool) {
	// Add readahead & merge adjacent requests
	readRanges = mergeRA(readRanges, readAheadSize, inode.fs.flags.ReadMergeKB*1024)
	// The object has knownSize bytes. A range that ends up empty must not be
	// requested: GetBlob sends a request without a Range header for it, which
	// fetches the whole object and reads none of it.
	inObject := readRanges[:0]
	for _, rr := range readRanges {
		if rr.End > inode.knownSize {
			rr.End = inode.knownSize
		}
		if rr.Start < rr.End {
			inObject = append(inObject, rr)
		}
	}
	readRanges = inObject
	if len(readRanges) == 0 {
		return
	}

	// Split very large requests into smaller chunks to read in parallel
	readRanges = splitRA(readRanges, inode.fs.flags.ReadAheadParallelKB*1024)

	// Mark new ranges as being loaded from the server
	for _, rr := range readRanges {
		inode.buffers.AddLoading(rr.Start, rr.End-rr.Start)
	}

	// Send requests
	if inode.readCond == nil {
		inode.readCond = sync.NewCond(&inode.mu)
	}
	cloud, key := inode.cloud()
	if inode.oldParent != nil {
		_, key = inode.oldParent.cloud()
		key = appendChildName(key, inode.oldName)
	}
	knownETag := inode.knownETag

	for _, rr := range readRanges {
		go inode.retryReadWithETag(cloud, key, rr.Start, rr.End-rr.Start, ignoreMemoryLimit, knownETag)
	}
}

func (inode *Inode) loadFromDisk(diskRanges []Range) (allocated int64, err error) {
	err = inode.OpenCacheFD()
	if err != nil {
		return
	}
	for _, rr := range diskRanges {
		readSize := rr.End - rr.Start
		data := make([]byte, readSize)
		_, err = inode.DiskCacheFD.ReadAt(data, int64(rr.Start))
		if err == nil {
			inode.buffers.ReviveFromDisk(rr.Start, data)
			allocated += int64(readSize)
		}
	}
	return
}

// LOCKS_REQUIRED(inode.mu)
func (inode *Inode) loadDiskBackedBuffers(offset, size uint64) error {
	diskRanges := inode.buffers.AddLoadingFromDisk(offset, size)
	if len(diskRanges) == 0 {
		return nil
	}

	allocated, err := inode.loadFromDisk(diskRanges)

	// Match LoadRange: memory accounting can block, so don't hold inode.mu.
	inode.mu.Unlock()
	inode.fs.bufferPool.Use(allocated, true)
	inode.mu.Lock()

	return err
}

func (inode *Inode) loadFromStagedFile(stagedFile *StagedFile, diskRanges []Range) (buffers []struct {
	offset uint64
	data   []byte
}, allocated int64, err error) {
	if stagedFile == nil {
		return nil, 0, syscall.EAGAIN
	}

	stagedFile.mu.Lock()
	defer stagedFile.mu.Unlock()

	if stagedFile.FD == nil {
		return nil, 0, syscall.EAGAIN
	}

	stagedFile.lastReadAt = time.Now()
	for _, rr := range diskRanges {
		readSize := rr.End - rr.Start
		data := make([]byte, readSize)
		n, err := stagedFile.FD.ReadAt(data, int64(rr.Start))
		if err != nil {
			return nil, 0, err
		}

		if n > 0 {
			allocated += int64(n)
			buffers = append(buffers, struct {
				offset uint64
				data   []byte
			}{
				offset: rr.Start,
				data:   data[:n],
			})
		}
	}

	return
}

func (inode *Inode) loadFromExternalCache(offset uint64, size uint64, hash string) (allocated int64, totalDone uint64, err error) {
	if readIntoCache, ok := inode.fs.flags.ExternalCacheClient.(cfg.ContentCacheReadInto); ok {
		atomic.AddInt64(&inode.fs.stats.externalReadIntoAttempts, 1)
		if size > uint64(int(^uint(0)>>1)) {
			atomic.AddInt64(&inode.fs.stats.externalReadIntoMisses, 1)
			return 0, 0, errContentNotFound
		}
		buf := make([]byte, int(size))
		n, err := inode.fs.externalCacheReadContentInto(readIntoCache, hash, int64(offset), buf)
		if err == nil && n == int64(size) {
			atomic.AddInt64(&inode.fs.stats.externalReadIntoHits, 1)
			atomic.AddInt64(&inode.fs.stats.externalReadIntoBytes, n)
			inode.mu.Lock()
			allocated += inode.buffers.Add(offset, buf, BUF_CLEAN, false)
			inode.mu.Unlock()
			inode.readCond.Broadcast()
			return allocated, size, nil
		}
		if err != nil && !isExternalCacheMiss(err) {
			atomic.AddInt64(&inode.fs.stats.externalReadIntoMisses, 1)
			return 0, 0, fmt.Errorf("%w: %w", errExternalCacheUnavailable, err)
		}
		atomic.AddInt64(&inode.fs.stats.externalReadIntoMisses, 1)
	}

	if inode.fs.flags.ExternalCacheStreamingEnabled {
		atomic.AddInt64(&inode.fs.stats.externalStreamAttempts, 1)
		contentChan, err := inode.fs.externalCacheGetContentStream(inode.fs.flags.ExternalCacheClient, hash, int64(offset), int64(size))
		if err != nil || contentChan == nil {
			atomic.AddInt64(&inode.fs.stats.externalStreamMisses, 1)
			if err != nil && !isExternalCacheMiss(err) {
				return 0, 0, fmt.Errorf("%w: %w", errExternalCacheUnavailable, err)
			}
			return 0, 0, errContentNotFound
		}

		streamTimeout := inode.fs.externalCacheReadTimeout()
		streamTimer := time.NewTimer(streamTimeout)
		defer streamTimer.Stop()
		resetStreamTimer := func() {
			if !streamTimer.Stop() {
				select {
				case <-streamTimer.C:
				default:
				}
			}
			streamTimer.Reset(streamTimeout)
		}
		streamOpen := true
		for streamOpen {
			var chunk []byte
			var ok bool
			select {
			case chunk, ok = <-contentChan:
				if !ok {
					streamOpen = false
					continue
				}
				resetStreamTimer()
			case <-streamTimer.C:
				atomic.AddInt64(&inode.fs.stats.externalStreamMisses, 1)
				return allocated, 0, inode.fs.externalCacheStreamReceiveTimeout("GetContentStream.receive", hash, streamTimeout)
			}
			if len(chunk) == 0 {
				continue
			}
			if uint64(len(chunk)) > size-totalDone {
				atomic.AddInt64(&inode.fs.stats.externalStreamMisses, 1)
				return allocated, 0, errContentNotFound
			}

			inode.mu.Lock()
			allocated += inode.buffers.Add(offset+totalDone, chunk, BUF_CLEAN, false)
			inode.mu.Unlock()
			totalDone += uint64(len(chunk))
			inode.readCond.Broadcast()
		}

		if totalDone != size {
			atomic.AddInt64(&inode.fs.stats.externalStreamMisses, 1)
			return allocated, 0, errContentNotFound
		}

		atomic.AddInt64(&inode.fs.stats.externalStreamHits, 1)
		atomic.AddInt64(&inode.fs.stats.externalStreamBytes, int64(totalDone))
		return allocated, totalDone, nil
	}

	atomic.AddInt64(&inode.fs.stats.externalUnaryAttempts, 1)
	buf, err := inode.fs.externalCacheGetContent(inode.fs.flags.ExternalCacheClient, hash, int64(offset), int64(size))
	if err != nil || buf == nil || uint64(len(buf)) != size {
		atomic.AddInt64(&inode.fs.stats.externalUnaryMisses, 1)
		if err != nil && !isExternalCacheMiss(err) {
			return 0, 0, fmt.Errorf("%w: %w", errExternalCacheUnavailable, err)
		}
		return 0, 0, errContentNotFound
	}

	totalDone = uint64(len(buf))
	atomic.AddInt64(&inode.fs.stats.externalUnaryHits, 1)
	atomic.AddInt64(&inode.fs.stats.externalUnaryBytes, int64(totalDone))

	// Cache the result
	inode.mu.Lock()
	allocated += inode.buffers.Add(offset, buf, BUF_CLEAN, false)
	inode.mu.Unlock()

	// Notify waiting readers
	inode.readCond.Broadcast()
	return allocated, totalDone, nil
}

// Load some inode data into memory
// Must be called with inode.mu taken
// Loaded range should be guarded against eviction by adding it into inode.readRanges
func (inode *Inode) LoadRange(offset, size uint64, readAheadSize uint64, ignoreMemoryLimit bool) (miss bool, err error) {
	if offset >= inode.Attributes.Size {
		return
	}
	if offset+size >= inode.Attributes.Size {
		size = inode.Attributes.Size - offset
	}
	raSize := size
	if raSize < readAheadSize {
		raSize = readAheadSize
	}
	if offset+raSize > inode.Attributes.Size {
		raSize = inode.Attributes.Size - offset
	}

	stagedFile := inode.StagedFile
	isStagedFile := inode.fs.flags.StagedWriteModeEnabled && stagedFile != nil

	// Collect requests to the server and disk
	readRanges, loading, flushCleared := inode.buffers.GetHoles(offset, raSize)
	if flushCleared && !isStagedFile {
		// One of the buffers is saved as a part and then removed
		// We must complete multipart upload to be able to read it back
		return true, syscall.ESPIPE
	}

	if len(readRanges) > 0 {
		miss = true

		// If staged write mode is enabled, try to load from the staged file
		if isStagedFile {
			if maxStagedRead := inode.fs.flags.ReadAheadParallelKB * 1024; maxStagedRead > 0 {
				readRanges = splitRA(readRanges, maxStagedRead)
			}
			for _, rr := range readRanges {
				inode.buffers.AddLoading(rr.Start, rr.End-rr.Start)
			}

			if len(readRanges) > 0 {
				// Unlock mutex before doing blocking I/O
				inode.mu.Unlock()
				if stagedReadAfterAddLoadingHook != nil {
					stagedReadAfterAddLoadingHook()
				}
				buffers, allocated, err := inode.loadFromStagedFile(stagedFile, readRanges)
				if err == nil {
					inode.fs.bufferPool.Use(allocated, true)
				}
				inode.mu.Lock()

				if err != nil {
					for _, rr := range readRanges {
						inode.buffers.RemoveLoading(rr.Start, rr.End-rr.Start)
					}
					if inode.readCond != nil {
						inode.readCond.Broadcast()
					}
					if inode.StagedFile == nil {
						if inode.missesBytesPastObject(readRanges, offset+size) {
							return miss, syscall.ERANGE
						}
						inode.loadFromServer(readRanges, readAheadSize, ignoreMemoryLimit)
						err = nil
					} else {
						return miss, err
					}
				} else {
					// Apply the loaded buffers while holding the mutex
					for _, buf := range buffers {
						inode.buffers.ReviveFromStagedFile(buf.offset, buf.data)
					}
					if inode.readCond != nil {
						inode.readCond.Broadcast()
					}
				}
			}
		} else {
			if inode.missesBytesPastObject(readRanges, offset+size) {
				return true, syscall.ERANGE
			}
			inode.loadFromServer(readRanges, readAheadSize, ignoreMemoryLimit)
		}
	}

	if inode.fs.flags.CachePath != "" {
		diskRanges := inode.buffers.AddLoadingFromDisk(offset, size)
		if len(diskRanges) > 0 {
			allocated, err := inode.loadFromDisk(diskRanges)

			// Correct memory usage without the inode lock
			inode.mu.Unlock()
			inode.fs.bufferPool.Use(allocated, true)
			inode.mu.Lock()

			// Return on error
			if err != nil {
				return miss, err
			}
		}
	}

	// Wait for the data to load
	if len(readRanges) > 0 || loading {
		// Ensure readCond is initialized before waiting
		if inode.readCond == nil {
			inode.readCond = sync.NewCond(&inode.mu)
		}
		waitDeadline := time.Now().Add(inode.fs.readLoadingTimeout())
		for {
			_, _, err := inode.buffers.GetData(offset, size, false)
			if err == ErrBufferIsLoading {
				if time.Now().After(waitDeadline) {
					err = fmt.Errorf("%w: path=%q offset=%d size=%d timeout=%s", errReadLoadingStalled, inode.FullName(), offset, size, inode.fs.readLoadingTimeout())
					log.Warnf("geesefs read loading stalled: %v", err)
					inode.readError = errReadLoadingStalled
					inode.buffers.RemoveLoading(offset, size)
					inode.readCond.Broadcast()
					return true, err
				}
				// still loading
				inode.waitReadCondUntil(waitDeadline)
			} else if err == ErrBufferIsMissing {
				// loading buffer disappeared => read error
				err = inode.readError
				if err == nil {
					err = syscall.EIO
				}
				return true, err
			} else {
				return true, nil
			}
		}
	}

	return
}

func (fs *Goofys) readLoadingTimeout() time.Duration {
	if fs != nil && fs.flags != nil && fs.flags.HTTPTimeout > 0 {
		return fs.flags.HTTPTimeout
	}
	return 30 * time.Second
}

func (inode *Inode) waitReadCondUntil(deadline time.Time) {
	if inode == nil || inode.readCond == nil {
		return
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return
	}

	timer := time.AfterFunc(remaining, func() {
		inode.readCond.Broadcast()
	})
	inode.readCond.Wait()
	timer.Stop()
}

func (inode *Inode) retryRead(cloud StorageBackend, key string, offset, size uint64, ignoreMemoryLimit bool) {
	inode.mu.Lock()
	knownETag := inode.knownETag
	inode.mu.Unlock()
	inode.retryReadWithETag(cloud, key, offset, size, ignoreMemoryLimit, knownETag)
}

func (inode *Inode) retryReadWithETag(cloud StorageBackend, key string, offset, size uint64, ignoreMemoryLimit bool, knownETag string) {
	// Maybe free some buffers first
	if inode.fs.flags.UseEnomem {
		err := inode.fs.bufferPool.Use(int64(size), ignoreMemoryLimit)
		if err != nil {
			log.Errorf("Error reading %v +%v of %v: %v", offset, size, key, err)
			inode.mu.Lock()
			inode.setReadErrorLocked(err)
			inode.buffers.RemoveLoading(offset, size)
			inode.mu.Unlock()
			inode.readCond.Broadcast()
			return
		}
	}
	inode.mu.Lock()
	inode.LockRange(offset, size, false)
	var (
		hash      string
		hashFound bool
		ifMatch   *string
	)
	if inode.userMetadata != nil {
		if hashValue, ok := inode.userMetadata[inode.fs.flags.HashAttr]; ok {
			hash = string(hashValue)
			hashFound = true
		}
	}
	if knownETag != "" {
		ifMatch = &knownETag
	}
	inode.mu.Unlock()

	// We want to retry all errors and sometimes even OK states because S3 may
	// sometimes return 200 or 206 and then drop the connection if some data
	// is temporarily unavailable (err would be io.EOF in that case)
	allocated := int64(0)
	curOffset, curSize := offset, size
	err := ReadBackoff(inode.fs.flags, func(attempt int) error {
		var alloc int64 = 0
		var done uint64 = 0
		var err error = nil

		if inode.fs.flags.ExternalCacheClient != nil && hashFound {
			alloc, done, err = inode.loadFromExternalCache(curOffset, curSize, hash)
			if err != nil {
				var fallbackAlloc int64
				var fallbackDone uint64
				fallbackAlloc, fallbackDone, err = inode.sendRead(cloud, key, curOffset, curSize, ifMatch)
				alloc += fallbackAlloc
				done = fallbackDone
				if fallbackDone > 0 {
					if curOffset == 0 {
						inode.fs.CacheFileInExternalCacheFromReadBuffers(inode)
					} else {
						inode.fs.CacheFileInExternalCache(inode)
					}
				}
			}
		} else {
			alloc, done, err = inode.sendRead(cloud, key, curOffset, curSize, ifMatch)
		}

		if err != nil && shouldRetry(err) {
			s3Log.Warnf("Error reading %v +%v of %v (attempt %v): %v", curOffset, curSize, key, attempt, err)
		}

		curOffset += done
		curSize -= done
		allocated += alloc
		return err
	})

	if !inode.fs.flags.UseEnomem {
		inode.fs.bufferPool.Use(int64(allocated), true)
	} else if allocated != int64(size) {
		inode.fs.bufferPool.Use(int64(allocated)-int64(size), true)
	}

	inode.mu.Lock()
	inode.buffers.RemoveLoading(offset, size)
	inode.UnlockRange(offset, size, false)
	inode.setReadErrorLocked(err)
	inode.mu.Unlock()
	if err != nil {
		inode.readCond.Broadcast()
	}
}

func (inode *Inode) sendRead(cloud StorageBackend, key string, offset, size uint64, ifMatch *string) (allocated int64, totalDone uint64, err error) {
	if size == 0 {
		// GetBlob has no way to ask for zero bytes: it would fetch the object.
		return 0, 0, nil
	}
	atomic.AddInt64(&inode.fs.stats.cloudReadRequests, 1)
	resp, err := cloud.GetBlob(&GetBlobInput{
		Key:     key,
		Start:   offset,
		Count:   size,
		IfMatch: ifMatch,
	})
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()

	for size > 0 {
		// Read the result in smaller parts so parallelism can be utilized better
		bs := size
		if bs > READ_BUF_SIZE {
			bs = READ_BUF_SIZE
		}
		buf := make([]byte, bs)
		done := uint64(0)
		for done < bs {
			n, err := resp.Body.Read(buf[done:])
			done += uint64(n)
			if err != nil && (err != io.EOF || done < bs) {
				return allocated, totalDone, err
			}
		}

		// Cache part of the result
		inode.mu.Lock()
		if inode.userMetadata == nil {
			// Cache xattrs
			inode.fillXattrFromHead(&(*resp).HeadBlobOutput)
		}
		allocated += inode.buffers.Add(offset, buf, BUF_CLEAN, false)
		inode.mu.Unlock()
		size -= done
		offset += done
		totalDone += done
		atomic.AddInt64(&inode.fs.stats.cloudReadBytes, int64(done))
		// Notify waiting readers
		inode.readCond.Broadcast()
	}
	return allocated, totalDone, nil
}

// LockRange/UnlockRange could be moved into buffer_list.go, but they still have
// to be stored separately from buffers and can't be a refcount - otherwise
// an overwrite would reset the reference count and break locking
func (inode *Inode) LockRange(offset uint64, size uint64, flushing bool) {
	inode.readRanges = append(inode.readRanges, ReadRange{
		Offset:   offset,
		Size:     size,
		Flushing: flushing,
	})
}

func (inode *Inode) UnlockRange(offset uint64, size uint64, flushing bool) {
	for i, v := range inode.readRanges {
		if v.Offset == offset && v.Size == size && v.Flushing == flushing {
			// append(inode.readRanges[0 : i], inode.readRanges[i+1 : ]...) was leading to corruption?..
			// reproduced in TestReadWriteMinimumMemory
			copy(inode.readRanges[i:], inode.readRanges[i+1:])
			inode.readRanges = inode.readRanges[0 : len(inode.readRanges)-1]
			break
		}
	}
}

func (inode *Inode) IsRangeLocked(offset uint64, size uint64, onlyFlushing bool) bool {
	for _, r := range inode.readRanges {
		if r.Offset < offset+size &&
			r.Offset+r.Size > offset &&
			(!onlyFlushing || r.Flushing) {
			return true
		}
	}
	return false
}

func (inode *Inode) CheckLoadRange(offset, size, readAheadSize uint64, ignoreMemoryLimit bool) (bool, error) {
	miss, err := inode.LoadRange(offset, size, readAheadSize, ignoreMemoryLimit)
	if err == syscall.ESPIPE {
		// Finalize multipart upload to get some flushed data back
		// We have to flush all parts that extend the file up until the last flushed part
		// Everything else can be copied on the server. Example:
		//
		// ON SERVER    [111111111111           ]
		// UPDATED      [2222222    222222222222]
		// FLUSHED      [22222             2    ]
		// READ EVICTED [  2                    ]
		// FLUSH NOW    [           2222222     ]
		// COPY NOW     [     111111            ]
		// WILL BECOME  [2222211111122222222    ]
		// FLUSH LATER  [     22            2222]
		//
		// But... simpler way is, in fact, to just block writers and flush the whole file
		inode.pauseWriters++
		for err == syscall.ESPIPE {
			inode.mu.Unlock()
			err = inode.SyncFile()
			inode.mu.Lock()
			if err == nil {
				_, err = inode.LoadRange(offset, size, readAheadSize, ignoreMemoryLimit)
			}
		}
		inode.pauseWriters--
		if inode.readCond != nil {
			inode.readCond.Broadcast()
		}
	}
	return miss, err
}

func (fh *FileHandle) trackRead(offset, size uint64) {
	if size == 0 {
		// Just in case if the length is zero
	} else if offset == fh.lastReadEnd {
		fh.seqReadSize += size
	} else {
		// Track sizes of last N read requests
		if len(fh.lastReadSizes) > 0 {
			if fh.lastReadSizes[fh.lastReadIdx] != 0 {
				fh.lastReadTotal -= fh.lastReadSizes[fh.lastReadIdx]
				fh.lastReadCount--
			}
			fh.lastReadSizes[fh.lastReadIdx] = fh.seqReadSize
			fh.lastReadTotal += fh.lastReadSizes[fh.lastReadIdx]
			fh.lastReadCount++
			fh.lastReadIdx = (fh.lastReadIdx + 1) % len(fh.lastReadSizes)
		}
		fh.seqReadSize = size
	}
	fh.lastReadEnd = offset + size
}

func (fh *FileHandle) getReadAhead() uint64 {
	ra := fh.inode.fs.flags.ReadAheadKB * 1024
	if fh.seqReadSize >= fh.inode.fs.flags.LargeReadCutoffKB*1024 {
		// Use larger readahead with 'pipelining'
		ra = fh.inode.fs.flags.ReadAheadLargeKB * 1024
	} else if fh.lastReadCount > 0 {
		// Disable readahead if last N read requests are smaller than X on average
		avg := (fh.seqReadSize + fh.lastReadTotal) / (1 + fh.lastReadCount)
		if avg <= fh.inode.fs.flags.SmallReadCutoffKB*1024 {
			// Use smaller readahead
			ra = fh.inode.fs.flags.ReadAheadSmallKB * 1024
		}
	}

	return ra
}

// shouldRetrieveHash returns true if we should retrieve the hash of the file
// from the server -- this costs an extra HEAD request, so we only do it for
// large files where the hash is not already present in user metadata.
func (fh *FileHandle) shouldRetrieveHash() bool {
	fh.inode.mu.Lock()
	defer fh.inode.mu.Unlock()

	if fh.inode.fs.flags.HashAttr == "" || fh.inode.StagedFile != nil {
		return false
	}

	if fh.inode.Attributes.Size < fh.inode.fs.flags.MinFileSizeForHashKB*1024 {
		return false
	}

	if fh.inode.isDir() {
		return false
	}

	if fh.inode.userMetadata != nil && len(fh.inode.userMetadata[fh.inode.fs.flags.HashAttr]) > 0 {
		return false
	}

	return !fh.inode.hashMetadataChecked
}

func (fh *FileHandle) retrieveHashMetadata() {
	fh.inode.mu.Lock()
	cloud, path := fh.inode.cloud()
	knownETag := fh.inode.knownETag
	knownSize := fh.inode.knownSize
	hashMetadataChecked := fh.inode.hashMetadataChecked
	fh.inode.mu.Unlock()
	head, err := cloud.HeadBlob(&HeadBlobInput{Key: path})
	if err == nil {
		registryHash := ""
		remoteMetadata := unescapeMetadata(head.Metadata)
		if len(remoteMetadata[fh.inode.fs.flags.HashAttr]) == 0 && head.ETag != nil {
			if hash, found := fh.inode.fs.lookupObjectContentHash(path, *head.ETag, head.Size); found {
				registryHash = hash
			}
		}
		fh.inode.mu.Lock()
		currentCloud, currentPath := fh.inode.cloud()
		cleanIdentity := currentCloud == cloud && currentPath == path &&
			fh.inode.knownETag == knownETag && fh.inode.knownSize == knownSize &&
			fh.inode.hashMetadataChecked == hashMetadataChecked &&
			fh.inode.CacheState == ST_CACHED && fh.inode.StagedFile == nil &&
			!fh.inode.buffers.AnyUnclean() && fh.inode.userMetadataDirty == 0 &&
			fh.inode.oldParent == nil && !fh.inode.renamingTo &&
			!fh.inode.hashMetadataDirty && !fh.inode.hashMetadataSync
		if !cleanIdentity {
			fh.inode.mu.Unlock()
			log.Debugf("Discarding stale hash metadata HEAD for %v", path)
			return
		}
		// Apply the identity and metadata atomically after proving that the inode
		// is still the same clean object for which the HEAD was issued.
		fh.inode.setFromBlobItemLocked(&head.BlobItemOutput)
		fh.inode.setMetadata(head.Metadata)
		if registryHash != "" {
			if fh.inode.userMetadata == nil {
				fh.inode.userMetadata = make(map[string][]byte)
			}
			fh.inode.userMetadata[fh.inode.fs.flags.HashAttr] = []byte(registryHash)
			log.Debugf("geesefs object hash registry hit: path=%q etag=%q size=%d hash=%q", path, NilStr(head.ETag), head.Size, registryHash)
		}
		fh.inode.hashMetadataChecked = true
		fh.inode.mu.Unlock()
	} else {
		log.Errorf("Error getting head blob: %v", err)
	}
}

func (fh *FileHandle) ReadFile(sOffset int64, sLen int64) (data [][]byte, bytesRead int, err error) {
	if sOffset < 0 || sLen < 0 {
		fh.abandonLazyRead("negative read offset or length", syscall.EINVAL)
		return nil, 0, syscall.EINVAL
	}
	if fh.shouldRetrieveHash() {
		fh.retrieveHashMetadata()
	}
	data, bytesRead, err = fh.readFileAfterHash(sOffset, sLen)
	fh.recordLazyRead(uint64(sOffset), uint64(sLen), data, bytesRead, err)
	return
}

func (fh *FileHandle) readFileAfterHash(sOffset int64, sLen int64) (data [][]byte, bytesRead int, err error) {
	offset := uint64(sOffset)
	size := uint64(sLen)

	fh.inode.logFuse("ReadFile", offset, size)
	defer func() {
		fh.inode.logFuse("< ReadFile", bytesRead, err)
		if err != nil {
			if err == io.EOF {
				err = nil
			}
		}
	}()

	// return cached buffers directly without locking
	// this only works well if readahead is large
	data, _, err = fh.inode.buffers.GetData(offset, size, false)
	if err == nil {
		atomic.AddInt64(&fh.inode.fs.stats.readBufferHits, 1)
		atomic.AddInt64(&fh.inode.fs.stats.readBufferBytes, int64(size))
		return data, int(size), nil
	}

	// Lock inode
	fh.inode.mu.Lock()
	defer fh.inode.mu.Unlock()

	if offset >= fh.inode.Attributes.Size {
		// nothing to read
		err = io.EOF
		return
	}
	if offset+size > fh.inode.Attributes.Size {
		size = fh.inode.Attributes.Size - offset
	}

	// Guard buffers against eviction
	fh.inode.LockRange(offset, size, false)
	defer fh.inode.UnlockRange(offset, size, false)

	// Check if anything requires to be loaded from the server. If an earlier
	// loader wedged after marking buffers as loading, clear those placeholders
	// once and issue a fresh origin read instead of waiting forever.
	ra := fh.getReadAhead()
	fh.trackRead(offset, size)
	var miss bool
	var requestErr error
	for attempt := 0; attempt < 2; attempt++ {
		if errors.Is(requestErr, errReadLoadingStalled) {
			fh.inode.readError = nil
		}
		miss, requestErr = fh.inode.CheckLoadRange(offset, size, ra, false)
		if !errors.Is(requestErr, errReadLoadingStalled) {
			break
		}
		log.Warnf("geesefs retrying stalled read loading: path=%q offset=%d size=%d attempt=%d", fh.inode.FullName(), offset, size, attempt+1)
	}
	if !miss {
		atomic.AddInt64(&fh.inode.fs.stats.readHits, 1)
	}

	mappedErr := mapAwsError(requestErr)
	if requestErr != nil {
		err = requestErr
		if mappedErr == syscall.EBUSY && fh.inode.canInvalidateReadConflictLocked() {
			log.Warnf("File %v changed remotely during a conditional read, discarding the stale cached identity", fh.inode.FullName())
			fh.inode.resetCache()
			if fh.inode.userMetadata != nil && fh.inode.fs.flags.HashAttr != "" {
				delete(fh.inode.userMetadata, fh.inode.fs.flags.HashAttr)
			}
			fh.inode.hashMetadataChecked = false
			fh.inode.readError = nil
			err = errReadIdentityChanged
		} else if mappedErr == syscall.ENOENT || mappedErr == syscall.ERANGE {
			// Object is deleted or resized remotely (416). Discard local version
			log.Warnf("File %v is deleted or resized remotely, discarding local changes", fh.inode.FullName())
			fh.inode.resetCache()
		}
		return
	}

	// return cached buffers directly without copying
	data, _, err = fh.inode.buffers.GetData(offset, size, false)
	if err != nil {
		return nil, 0, syscall.EIO
	}

	// Don't exceed IOV_MAX-1 for writev.
	if len(data) > IOV_MAX-1 {
		var tail []byte
		for i := IOV_MAX - 2; i < len(data); i++ {
			tail = append(tail, data[i]...)
		}
		data = append(data[0:IOV_MAX-2], tail)
	}

	bytesRead = int(size)
	return
}

// LOCKS_REQUIRED(inode.mu)
func (inode *Inode) canInvalidateReadConflictLocked() bool {
	return inode.CacheState == ST_CACHED && inode.StagedFile == nil &&
		!inode.buffers.AnyUnclean() && inode.userMetadataDirty == 0 &&
		inode.oldParent == nil && !inode.renamingTo &&
		!inode.hashMetadataDirty && !inode.hashMetadataSync
}

// LOCKS_REQUIRED(inode.mu)
func (inode *Inode) setReadErrorLocked(err error) {
	// Parallel range loaders share readError. Once any range discovers that the
	// pinned object identity changed, a later successful range must not erase
	// that conflict before the waiting foreground read can invalidate the inode.
	if mapAwsError(inode.readError) == syscall.EBUSY && mapAwsError(err) != syscall.EBUSY {
		return
	}
	inode.readError = err
}

// markDirty records that this handle changed the file. The first call
// registers the handle as one of the inode's writers.
func (fh *FileHandle) markDirty() {
	if atomic.CompareAndSwapInt32(&fh.dirty, 0, 1) {
		atomic.AddInt32(&fh.inode.writeHandles, 1)
	}
}

func (fh *FileHandle) isDirty() bool {
	return atomic.LoadInt32(&fh.dirty) != 0
}

func (fh *FileHandle) Release() {
	fh.abandonLazyRead("file handle released", nil)

	// LookUpInode accesses fileHandles without mutex taken, so use atomics for now
	n := atomic.AddInt32(&fh.inode.fileHandles, -1)
	if n == -1 {
		panic(fmt.Sprintf("Released more file handles than acquired, n = %v", n))
	}
	if n == 0 {
		fh.inode.Parent.addModified(-1)
	}
	if fh.isDirty() {
		atomic.AddInt32(&fh.inode.writeHandles, -1)
	}
	fh.inode.fs.WakeupFlusher()
}

func (inode *Inode) getMultiReader(offset, size uint64) (reader *MultiReader, ids map[uint64]bool, err error) {
	inode.buffers.SplitAt(offset)
	inode.buffers.SplitAt(offset + size)
	data, ids, err := inode.buffers.GetData(offset, size, true)
	if err != nil {
		return nil, nil, err
	}
	reader = NewMultiReader()
	for _, buf := range data {
		reader.AddBuffer(buf)
	}
	return reader, ids, err
}

func (inode *Inode) multipartPartSource(reader *MultiReader, key string, part uint64) (*multipartPartSource, error) {
	if _, err := reader.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	if !inode.shouldHashFlushedFile(inode.Attributes.Size) {
		return &multipartPartSource{body: reader}, nil
	}

	dir := inode.fs.flags.CachePath
	if dir != "" {
		if err := os.MkdirAll(dir, 0700); err != nil {
			log.Debugf("Failed to create cache temp dir %q for multipart upload source: %v", dir, err)
			dir = ""
		}
	}
	tmp, err := os.CreateTemp(dir, ".geesefs-mpu-part-*")
	if err != nil && dir != "" {
		tmp, err = os.CreateTemp("", ".geesefs-mpu-part-*")
	}
	if err != nil {
		return nil, err
	}

	source := &multipartPartSource{
		body:       tmp,
		file:       tmp,
		path:       tmp.Name(),
		removePath: true,
	}
	defer func() {
		if err != nil {
			_ = source.Close()
		}
	}()

	written, err := io.CopyBuffer(tmp, reader, make([]byte, READ_BUF_SIZE))
	if err != nil {
		return nil, err
	}
	if uint64(written) != reader.Len() {
		return nil, fmt.Errorf("short multipart source spool for %v part %d: wrote %d of %d bytes", key, part, written, reader.Len())
	}
	if _, err = tmp.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return source, nil
}

func (inode *Inode) recordFlushError(err error) {
	inode.flushError = err
	inode.flushErrorTime = time.Now()
	// The original idea was to schedule retry only if err != nil
	// However, current version unblocks flushing in case of bugs, so... okay. Let it be
	inode.fs.ScheduleRetryFlush()
}

func (inode *Inode) TryFlush(priority int) bool {
	inode.mu.Lock()
	if inode.hasUnpersistedStagedFileLocked() {
		// Staged-write files are persisted by Goofys.flushStagedFileDirect.
		// Letting the generic dirty-part flusher run here can try to copy
		// ranges from a cloud object that has not been created yet.
		inode.mu.Unlock()
		return false
	}
	inode.mu.Unlock()

	overDeleted := false
	parent := inode.Parent
	if parent != nil {
		parent.mu.Lock()
		if parent.dir.DeletedChildren != nil {
			_, overDeleted = parent.dir.DeletedChildren[inode.Name]
		}
		parent.mu.Unlock()
	}
	inode.mu.Lock()
	defer inode.mu.Unlock()
	if inode.Parent != parent {
		return false
	}
	if inode.hasUnpersistedStagedFileLocked() {
		return false
	}

	if inode.flushError != nil && time.Now().Sub(inode.flushErrorTime) < inode.fs.flags.RetryInterval {
		inode.fs.ScheduleRetryFlush()
		return false
	}
	if inode.CacheState == ST_DELETED {
		if inode.IsFlushing == 0 && (!inode.isDir() || atomic.LoadInt64(&inode.dir.ModifiedChildren) == 0) {
			inode.SendDelete()
			return true
		}
	} else if (inode.CacheState == ST_CREATED || inode.CacheState == ST_MODIFIED) && inode.isDir() {
		if inode.IsFlushing == 0 && !overDeleted {
			inode.SendMkDir()
			return true
		}
	} else if inode.CacheState == ST_CREATED || inode.CacheState == ST_MODIFIED {
		if overDeleted {
			return false
		}

		return inode.sendUpload(priority)
	} else if inode.CacheState == ST_CACHED && inode.hashMetadataDirty && !inode.hashMetadataSync &&
		inode.oldParent == nil && inode.userMetadataDirty == 0 {
		inode.sendHashUpdateMeta()
		return true
	}

	return false
}

// LOCKS_REQUIRED(inode.mu)
func (inode *Inode) hasUnpersistedStagedFileLocked() bool {
	return inode.StagedFile != nil && !inode.StagedFile.AwaitingRemoteRename()
}

func (inode *Inode) sendUpload(priority int) bool {
	if inode.oldParent != nil && inode.IsFlushing == 0 && inode.mpu == nil {
		// Rename file
		inode.sendRename()

		return true
	}

	if inode.CacheState == ST_MODIFIED && inode.userMetadataDirty != 0 &&
		inode.oldParent == nil && inode.IsFlushing == 0 {
		hasDirty := inode.buffers.AnyUnclean()
		if !hasDirty {
			// Update metadata by COPYing into the same object
			// It results in the optimized implementation in S3
			inode.sendUpdateMeta()
			return true
		}
	}

	if inode.IsFlushing >= inode.fs.flags.MaxParallelParts {
		return false
	}

	smallFile := inode.Attributes.Size <= inode.fs.flags.SinglePartMB*1024*1024
	canPatch := inode.fs.flags.UsePatch &&
		// Can only patch modified inodes with completed MPUs.
		inode.CacheState == ST_MODIFIED && inode.mpu == nil &&
		// In current implemetation we should not patch big simple objects. Reupload them as multiparts first.
		// If current ETag is unknown, try patching anyway, so that we don't trigger an unecessary mpu.
		(inode.uploadedAsMultipart() || inode.knownETag == "" || smallFile) &&
		// Current PATCH works incorrectly when updating an empty file. Do not update the empty file using PATCH.
		inode.knownSize > 0 &&
		// Currently PATCH does not support truncates. If the file was truncated, reupload it.
		inode.knownSize <= inode.Attributes.Size

	if canPatch {
		return inode.patchObjectRanges()
	}

	if smallFile && inode.mpu == nil {
		// Don't flush small files with active file handles (if not under memory pressure)
		if inode.IsFlushing == 0 && (inode.fileHandles == 0 || inode.forceFlush || atomic.LoadInt32(&inode.fs.wantFree) > 0) {
			// Don't accidentally trigger a parallel multipart flush
			inode.IsFlushing += inode.fs.flags.MaxParallelParts
			atomic.AddInt64(&inode.fs.stats.flushes, 1)
			atomic.AddInt64(&inode.fs.activeFlushers, 1)
			go inode.flushSmallObject()
			return true
		}
		return false
	}

	// Initiate multipart upload, if not yet
	if inode.mpu == nil {
		// Wait for other updates to complete.
		if inode.IsFlushing > 0 {
			return false
		}

		if inode.fs.flags.UsePatch && inode.fs.flags.PreferPatchUploads {
			inode.uploadMinMultipart()
		} else {
			inode.sendStartMultipart()
		}
		return true
	}

	// Pick part(s) to flush
	initiated, shouldComplete := inode.sendUploadParts(priority)
	if initiated {
		return true
	}

	rangeLocked := inode.IsRangeLocked(0, inode.Attributes.Size, true)
	canComplete := shouldComplete && !rangeLocked

	if canComplete && (inode.fileHandles == 0 || inode.forceFlush || atomic.LoadInt32(&inode.fs.wantFree) > 0) {
		// Complete the multipart upload
		inode.IsFlushing += inode.fs.flags.MaxParallelParts
		atomic.AddInt64(&inode.fs.stats.flushes, 1)
		atomic.AddInt64(&inode.fs.activeFlushers, 1)

		go func() {
			inode.mu.Lock()
			inode.completeMultipart()
			inode.IsFlushing -= inode.fs.flags.MaxParallelParts
			inode.mu.Unlock()
			atomic.AddInt64(&inode.fs.activeFlushers, -1)
			inode.fs.WakeupFlusher()
		}()

		return true
	}

	return false
}

func (inode *Inode) sendRename() {
	cloud, key := inode.cloud()
	if inode.isDir() {
		key += "/"
	}

	inode.IsFlushing += inode.fs.flags.MaxParallelParts
	atomic.AddInt64(&inode.fs.stats.flushes, 1)
	atomic.AddInt64(&inode.fs.activeFlushers, 1)

	_, from := inode.oldParent.cloud()
	from = appendChildName(from, inode.oldName)

	oldParent := inode.oldParent
	oldName := inode.oldName
	newParent := inode.Parent
	newName := inode.Name
	inode.renamingTo = true
	skipRename := false

	if inode.isDir() {
		from += "/"
		skipRename = true
	}

	go func() {
		var err error
		if !inode.isDir() || !inode.fs.flags.NoDirObject {
			// We don't use RenameBlob here even for hypothetical clouds that support it (not S3),
			// because if we used it we'd have to do it under the inode lock. Because otherwise
			// a parallel read could hit a non-existing name. So, with S3, we do it in 2 passes.
			// First we copy the object, change the inode name, and then we delete the old copy.
			inode.fs.addInflightChange(key)
			_, err = cloud.CopyBlob(&CopyBlobInput{
				Source:      from,
				Destination: key,
			})
			inode.fs.completeInflightChange(key)
			notFoundIgnore := false
			if err != nil {
				mappedErr := mapAwsError(err)
				// Rename the old directory object to copy xattrs from it if it has them
				// We're almost never sure if the directory is implicit or not so we
				// always try to rename the directory object, but ignore NotFound errors
				if mappedErr == syscall.ENOENT && skipRename {
					err = nil
					notFoundIgnore = true
				} else if mappedErr == syscall.ENOENT || mappedErr == syscall.ERANGE {
					inode.mu.Lock()
					stagedFile := inode.StagedFile
					retryFromLocal := stagedFile != nil && stagedFile.AwaitingRemoteRename() && stagedFile.PrepareDirectUpload()
					if retryFromLocal {
						retryParent := inode.oldParent
						retryName := inode.oldName
						inode.oldParent = nil
						inode.oldName = ""
						inode.renamingTo = false
						inode.recordFlushError(nil)
						if inode.CacheState == ST_CACHED {
							inode.SetCacheState(ST_MODIFIED)
						}
						inode.mu.Unlock()

						s3Log.Warnf("Remote rename source %v was unavailable for inode %v; preserving the staged generation and uploading %v directly", from, inode.Id, key)
						if retryParent != nil {
							retryParent.mu.Lock()
							if retryParent.dir.DeletedChildren[retryName] == inode {
								delete(retryParent.dir.DeletedChildren, retryName)
								retryParent.addModified(-1)
							}
							retryParent.mu.Unlock()
						}
						inode.fs.WakeupFlusher()
					} else {
						newParent := inode.Parent
						conflictParent := inode.oldParent
						conflictName := inode.oldName
						inode.oldParent = nil
						inode.oldName = ""
						inode.renamingTo = false
						inode.resetCache()
						inode.mu.Unlock()

						s3Log.Warnf("Conflict detected (inode %v): failed to copy %v to %v: %v. File is removed remotely, dropping cache", inode.Id, from, key, err)
						newParent.removeChild(inode)
						if conflictParent != nil {
							conflictParent.mu.Lock()
							if _, ok := conflictParent.dir.DeletedChildren[conflictName]; ok {
								delete(conflictParent.dir.DeletedChildren, conflictName)
								conflictParent.addModified(-1)
							}
							conflictParent.mu.Unlock()
						}
					}
				} else {
					log.Warnf("Failed to copy %v to %v (rename): %v", from, key, err)
					inode.mu.Lock()
					var completedStagedFile *StagedFile
					var completedHash []byte
					var completedSize uint64
					inode.recordFlushError(err)
					inode.renamingTo = false
					if inode.Parent == oldParent && inode.Name == oldName {
						// Someone renamed the inode back to the original name
						// ...while we failed to copy it :)
						inode.oldParent = nil
						inode.oldName = ""
						inode.Parent.addModified(-1)
						if (inode.CacheState == ST_MODIFIED || inode.CacheState == ST_CREATED) &&
							!inode.isStillDirty() && !inode.hasUnpersistedStagedFileLocked() {
							inode.SetCacheState(ST_CACHED)
							inode.SetAttrTime(time.Now())
						}
						completedStagedFile, completedHash, completedSize = inode.detachUploadedStagedFileLocked()
					}
					inode.mu.Unlock()
					if completedStagedFile != nil {
						inode.fs.finalizeStagedFile(inode, completedStagedFile, completedHash, completedSize)
					}
				}
			}
			if err == nil {
				log.Debugf("Copied %v to %v (rename)", from, key)
				delKey := from
				delParent := oldParent
				delName := oldName
				inode.mu.Lock()
				var completedStagedFile *StagedFile
				var completedHash []byte
				var completedSize uint64
				// Now we know that the object is accessible by the new name
				if inode.Parent == newParent && inode.Name == newName {
					// Just clear the old path
					inode.oldParent = nil
					inode.oldName = ""
				} else if inode.Parent == oldParent && inode.Name == oldName {
					// Someone renamed the inode back to the original name(!)
					inode.oldParent = nil
					inode.oldName = ""
					// Delete the new key instead of the old one (?)
					delKey = key
					delParent = newParent
					delName = newName
				} else {
					// Someone renamed the inode again(!)
					inode.oldParent = newParent
					inode.oldName = newName
				}
				if (inode.CacheState == ST_MODIFIED || inode.CacheState == ST_CREATED) &&
					!inode.isStillDirty() && !inode.hasUnpersistedStagedFileLocked() {
					inode.SetCacheState(ST_CACHED)
					inode.SetAttrTime(time.Now())
				}
				inode.renamingTo = false
				completedStagedFile, completedHash, completedSize = inode.detachUploadedStagedFileLocked()
				inode.mu.Unlock()
				if completedStagedFile != nil {
					inode.fs.finalizeStagedFile(inode, completedStagedFile, completedHash, completedSize)
				}
				// Now delete the old key
				if !notFoundIgnore {
					inode.fs.addInflightChange(delKey)
					_, err = cloud.DeleteBlob(&DeleteBlobInput{
						Key: delKey,
					})
					inode.fs.completeInflightChange(delKey)
				}
				if err != nil {
					log.Debugf("Failed to delete %v during rename, will retry later", delKey)
					// Emulate a deleted file
					delParent.mu.Lock()
					delParent.fs.mu.Lock()
					tomb := NewInode(delParent.fs, delParent, delName)
					tomb.Id = delParent.fs.allocateInodeId()
					tomb.fs.inodes[tomb.Id] = tomb
					tomb.userMetadata = make(map[string][]byte)
					tomb.SetCacheState(ST_DELETED)
					tomb.recordFlushError(err)
					delParent.dir.DeletedChildren[delName] = tomb
					delParent.fs.mu.Unlock()
					delParent.mu.Unlock()
				} else {
					log.Debugf("Deleted %v - rename completed", from)
					// Remove from DeletedChildren of the old parent
					delParent.mu.Lock()
					delete(delParent.dir.DeletedChildren, delName)
					delParent.mu.Unlock()
					// And track ModifiedChildren because rename is special - it takes two parents
					delParent.addModified(-1)
				}
			}
		}

		inode.mu.Lock()
		inode.IsFlushing -= inode.fs.flags.MaxParallelParts
		atomic.AddInt64(&inode.fs.activeFlushers, -1)
		inode.fs.WakeupFlusher()
		inode.mu.Unlock()
	}()
}

// LOCKS_REQUIRED(inode.mu)
func (inode *Inode) detachUploadedStagedFileLocked() (*StagedFile, []byte, uint64) {
	if inode.oldParent != nil || inode.StagedFile == nil || !inode.StagedFile.AwaitingRemoteRename() {
		return nil, nil, 0
	}

	stagedFile := inode.StagedFile
	inode.StagedFile = nil
	inode.fs.stagedFiles.Delete(inode.Id)
	var hash []byte
	if inode.userMetadata != nil {
		hash = append(hash, inode.userMetadata[inode.fs.flags.HashAttr]...)
	}
	return stagedFile, hash, inode.Attributes.Size
}

func (inode *Inode) sendUpdateMeta() {
	// Update metadata by COPYing into the same object
	// It results in the optimized implementation in S3
	cloud, key := inode.cloud()
	if inode.isDir() {
		key += "/"
	}
	inode.userMetadataDirty = 0
	inode.IsFlushing += inode.fs.flags.MaxParallelParts
	atomic.AddInt64(&inode.fs.stats.flushes, 1)
	atomic.AddInt64(&inode.fs.activeFlushers, 1)
	copyIn := &CopyBlobInput{
		Source:      key,
		Destination: key,
		Size:        PUInt64(inode.knownSize),
		ETag:        PString(inode.knownETag),
		Metadata:    escapeMetadata(inode.userMetadata),
	}

	go func() {
		inode.fs.addInflightChange(key)
		_, err := cloud.CopyBlob(copyIn)
		inode.fs.completeInflightChange(key)
		inode.mu.Lock()
		inode.recordFlushError(err)

		if err != nil {
			mappedErr := mapAwsError(err)
			inode.userMetadataDirty = 2
			if mappedErr == syscall.EBUSY || mappedErr == syscall.ENOENT || mappedErr == syscall.ERANGE {
				// The source object changed, was deleted, or was resized remotely. The
				// cached version cannot be safely merged into that new generation.
				s3Log.Warnf("Conflict detected (inode %v): File %v changed, was deleted, or was resized remotely; discarding local changes", inode.Id, inode.FullName())
				inode.resetCache()
			}
			log.Warnf("Error flushing metadata using COPY for %v: %v", key, err)
		} else if inode.CacheState == ST_MODIFIED && !inode.isStillDirty() {
			inode.hashMetadataDirty = false
			inode.hashMetadataSync = false
			inode.SetCacheState(ST_CACHED)
			inode.SetAttrTime(time.Now())
		}

		inode.IsFlushing -= inode.fs.flags.MaxParallelParts
		atomic.AddInt64(&inode.fs.activeFlushers, -1)
		inode.fs.WakeupFlusher()
		inode.mu.Unlock()
	}()
}

func (inode *Inode) sendHashUpdateMeta() {
	if inode.hashMetadataSync || !inode.hashMetadataDirty || inode.userMetadataDirty != 0 || inode.fs.flags.HashAttr == "" {
		return
	}

	cloud, key := inode.cloud()
	if inode.isDir() {
		key += "/"
	}
	if inode.userMetadata == nil || len(inode.userMetadata[inode.fs.flags.HashAttr]) == 0 {
		inode.hashMetadataDirty = false
		return
	}

	inode.hashMetadataDirty = false
	inode.hashMetadataSync = true
	inode.IsFlushing += inode.fs.flags.MaxParallelParts
	atomic.AddInt64(&inode.fs.stats.flushes, 1)
	atomic.AddInt64(&inode.fs.activeFlushers, 1)
	copyIn := &CopyBlobInput{
		Source:      key,
		Destination: key,
		Size:        PUInt64(inode.knownSize),
		ETag:        PString(inode.knownETag),
		Metadata:    escapeMetadata(inode.userMetadata),
	}

	go func() {
		inode.fs.addInflightChange(key)
		_, err := cloud.CopyBlob(copyIn)
		inode.fs.completeInflightChange(key)
		inode.mu.Lock()
		defer func() {
			inode.IsFlushing -= inode.fs.flags.MaxParallelParts
			atomic.AddInt64(&inode.fs.activeFlushers, -1)
			inode.fs.WakeupFlusher()
			inode.mu.Unlock()
		}()

		inode.hashMetadataSync = false
		if err != nil {
			mappedErr := mapAwsError(err)
			if mappedErr == syscall.EBUSY || mappedErr == syscall.ENOENT || mappedErr == syscall.ERANGE {
				s3Log.Warnf("Deferred hash metadata publish lost compare-and-swap for %v, invalidating local cached metadata: %v", key, err)
				inode.hashMetadataDirty = false
				if inode.userMetadata != nil {
					delete(inode.userMetadata, inode.fs.flags.HashAttr)
				}
				inode.hashMetadataChecked = false
				inode.resetCache()
				return
			}
			inode.hashMetadataDirty = true
			log.Warnf("Deferred hash metadata publish failed for %v: %v", key, err)
			inode.fs.ScheduleRetryFlush()
			return
		}

		log.Debugf("Deferred hash metadata publish complete for %v", key)
	}()
}

func (inode *Inode) sendStartMultipart() {
	cloud, key := inode.cloud()
	if inode.isDir() {
		key += "/"
	}
	inode.IsFlushing += inode.fs.flags.MaxParallelParts
	atomic.AddInt64(&inode.fs.stats.flushes, 1)
	atomic.AddInt64(&inode.fs.activeFlushers, 1)
	go func() {
		inode.beginMultipartUpload(cloud, key)
		inode.IsFlushing -= inode.fs.flags.MaxParallelParts
		atomic.AddInt64(&inode.fs.activeFlushers, -1)
		inode.fs.WakeupFlusher()
		inode.mu.Unlock()
	}()
}

func (inode *Inode) beginMultipartUpload(cloud StorageBackend, key string) {
	params := &MultipartBlobBeginInput{
		Key:         key,
		ContentType: inode.fs.flags.GetMimeType(key),
	}
	if inode.userMetadataDirty != 0 {
		params.Metadata = escapeMetadata(inode.userMetadata)
		// userMetadataDirty == 1 indicates that metadata wasn't changed
		// since the multipart upload was initiated
		inode.userMetadataDirty = 1
	}
	resp, err := cloud.MultipartBlobBegin(params)
	inode.mu.Lock()
	inode.recordFlushError(err)
	if err != nil {
		log.Warnf("Failed to initiate multipart upload for %v: %v", key, err)
	} else {
		log.Debugf("Started multi-part upload of object %v", key)
		inode.mpu = resp
	}
}

func (inode *Inode) sendUploadParts(priority int) (bool, bool) {
	initiated := false
	shouldComplete := true
	flushInode := inode.fileHandles == 0 || inode.forceFlush
	wantFree := atomic.LoadInt32(&inode.fs.wantFree) > 0
	var partlyZero []uint64
	var fullyZero []uint64
	anyEvicted := false

	// Dirty parts should be flushed in the following order:
	// 1) completely filled non-zero non-RMW-evicted parts
	// 2) only when there are no more (priority 1) parts: partly filled non-RMW parts
	// 3) only when there are no (1) and (2) parts, but there exist RMW-evicted parts: zero parts
	inode.buffers.IterateDirtyParts(func(partNum uint64) bool {
		partOffset, partSize := inode.fs.partRange(partNum)
		if inode.IsRangeLocked(partOffset, partSize, true) {
			// Don't flush parts being currently flushed
			shouldComplete = false
			return true
		}
		if partNum == inode.fs.partNum(inode.lastWriteEnd) && !flushInode && !wantFree {
			// Don't write out the last part which is still written to (if not under memory pressure)
			shouldComplete = false
			return true
		}
		partEnd := partOffset + partSize
		var partDirty, partEvicted, partZero, partNonZero bool
		var lastBufferEnd uint64
		inode.buffers.Ascend(partOffset+1, func(end uint64, buf *FileBuffer) (cont bool, changed bool) {
			if buf.offset >= partEnd {
				return false, false
			}
			partDirty = partDirty || buf.state == BUF_DIRTY
			partEvicted = partEvicted || buf.state == BUF_FL_CLEARED
			partZero = partZero || buf.zero
			partNonZero = partNonZero || !buf.zero
			lastBufferEnd = end
			return true, false
		})
		partZero = partZero || lastBufferEnd < partEnd
		if !partDirty || partEvicted {
			// Don't flush parts which require RMW with evicted buffers
			anyEvicted = anyEvicted || partEvicted
		} else if partZero && !flushInode {
			// Don't flush parts with empty ranges UNLESS we're under memory pressure
			// and tried all parts without empty ranges, because flushing them may be
			// the only way to free memory
			if !partNonZero && priority >= 3 {
				fullyZero = append(fullyZero, partNum)
			}
			if wantFree && partNonZero && priority >= 2 {
				partlyZero = append(partlyZero, partNum)
			}
			shouldComplete = false
		} else {
			shouldComplete = false
			if inode.goFlushPart(partNum, partOffset, partSize, 1) {
				initiated = true
				if inode.flushLimitsExceeded() {
					return false
				}
			}
		}
		return true
	})
	if !initiated && len(partlyZero) > 0 {
		for _, partNum := range partlyZero {
			partOffset, partSize := inode.fs.partRange(partNum)
			initiated = initiated || inode.goFlushPart(partNum, partOffset, partSize, 2)
			if inode.flushLimitsExceeded() {
				break
			}
		}
	}
	if !initiated && anyEvicted && len(fullyZero) > 0 {
		for _, partNum := range fullyZero {
			partOffset, partSize := inode.fs.partRange(partNum)
			initiated = initiated || inode.goFlushPart(partNum, partOffset, partSize, 3)
			if inode.flushLimitsExceeded() {
				break
			}
		}
	}

	return initiated, shouldComplete
}

// LOCKS_REQUIRED(inode.mu)
func (inode *Inode) goFlushPart(partNum, partOffset, partSize uint64, priority uint64) bool {
	// Guard part against eviction
	inode.LockRange(partOffset, partSize, true)
	inode.IsFlushing++
	atomic.AddInt64(&inode.fs.stats.flushes, 1)
	atomic.AddInt64(&inode.fs.activeFlushers, 1)
	atomic.AddInt64(&inode.fs.flushPriorities[priority], 1)
	go func() {
		inode.mu.Lock()
		inode.flushPart(partNum)
		inode.UnlockRange(partOffset, partSize, true)
		inode.IsFlushing--
		inode.mu.Unlock()
		atomic.AddInt64(&inode.fs.flushPriorities[priority], -1)
		atomic.AddInt64(&inode.fs.activeFlushers, -1)
		inode.fs.WakeupFlusher()
	}()
	return true
}

func (inode *Inode) uploadedAsMultipart() bool {
	return strings.Contains(inode.knownETag, "-")
}

func (inode *Inode) uploadMinMultipart() {
	inode.IsFlushing += inode.fs.flags.MaxParallelParts
	atomic.AddInt64(&inode.fs.activeFlushers, 1)

	cloud, key := inode.cloud()
	if inode.isDir() {
		key += "/"
	}

	go func() {
		defer func() {
			inode.IsFlushing -= inode.fs.flags.MaxParallelParts
			atomic.AddInt64(&inode.fs.activeFlushers, -1)
			inode.fs.WakeupFlusher()
			inode.mu.Unlock()
		}()

		atomic.AddInt64(&inode.fs.stats.flushes, 1)
		inode.beginMultipartUpload(cloud, key)
		if inode.mpu == nil {
			return
		}

		if ok := inode.syncFlushPartsUpTo(2); !ok {
			inode.abortMultipart()
			return
		}

		partOffset, partSize := inode.fs.partRange(1)
		if inode.Attributes.Size < partOffset+partSize {
			partSize = inode.Attributes.Size - partOffset
		}

		atomic.AddInt64(&inode.fs.stats.flushes, 1)
		inode.commitMultipartUpload(2, partOffset+partSize)
		if inode.mpu != nil {
			inode.abortMultipart()
		}
	}()
}

func (inode *Inode) syncFlushPartsUpTo(part uint64) bool {
	if inode.mpu == nil {
		return false
	}
	for i := uint64(0); i < part; i++ {
		atomic.AddInt64(&inode.fs.stats.flushes, 1)
		inode.flushPart(i)
		if inode.mpu == nil || inode.mpu.Parts[i] == nil {
			return false
		}
	}
	return true
}

func (inode *Inode) patchObjectRanges() (initiated bool) {
	smallFile := inode.Attributes.Size <= inode.fs.flags.SinglePartMB*1024*1024
	wantFlush := inode.fileHandles == 0 || inode.forceFlush || atomic.LoadInt32(&inode.fs.wantFree) > 0

	if smallFile {
		if inode.flushLimitsExceeded() || !wantFlush {
			return
		}
		flushBufs := inode.buffers.Select(0, inode.Attributes.Size, func(buf *FileBuffer) bool { return buf.state == BUF_DIRTY })
		inode.patchSimpleObj(flushBufs)
		return true
	}

	updatedPartID := inode.fs.partNum(inode.lastWriteEnd)

	inode.buffers.IterateDirtyParts(func(part uint64) bool {
		if inode.flushLimitsExceeded() {
			return false
		}

		partStart, partSize := inode.fs.partRange(part)
		// In its current implementation PATCH doesn't support ranges with start offset larger than object size.
		if partStart > inode.knownSize {
			return false
		}

		var prevPart uint64
		if part > 0 {
			prevPart = part - 1
		}
		_, prevSize := inode.fs.partRange(prevPart)

		partEnd, rangeBorder := partStart+partSize, partSize != prevSize
		appendPatch, newPart := partEnd > inode.knownSize, partStart == inode.knownSize

		// When entering a new part range, we can't immediately switch to the new part size,
		// because we need to init a new part first.
		if newPart && rangeBorder {
			partEnd, partSize = partStart+prevSize, prevSize
		}

		smallTail := appendPatch && inode.Attributes.Size-partStart < partSize
		if smallTail && !wantFlush {
			return false
		}

		partLocked := inode.IsRangeLocked(partStart, partEnd, true)
		if partLocked || !wantFlush && part == updatedPartID {
			return true
		}

		inode.buffers.SplitAt(partStart)
		inode.buffers.SplitAt(partEnd)

		flushBufs := inode.buffers.Select(partStart, partEnd, func(buf *FileBuffer) bool {
			return buf.state == BUF_DIRTY && (!buf.zero || wantFlush || appendPatch)
		})
		if len(flushBufs) != 0 {
			inode.patchPart(partStart, partSize, flushBufs)
			initiated = true
		}
		return true
	})
	return
}

func (inode *Inode) flushLimitsExceeded() bool {
	return atomic.LoadInt64(&inode.fs.activeFlushers) >= inode.fs.flags.MaxFlushers ||
		inode.IsFlushing >= inode.fs.flags.MaxParallelParts
}

func (inode *Inode) patchSimpleObj(bufs []*FileBuffer) {
	size := inode.Attributes.Size

	inode.LockRange(0, size, true)
	inode.IsFlushing += inode.fs.flags.MaxParallelParts
	atomic.AddInt64(&inode.fs.stats.flushes, 1)
	atomic.AddInt64(&inode.fs.activeFlushers, 1)

	go func() {
		inode.mu.Lock()
		inode.patchFromBuffers(bufs, inode.fs.flags.SinglePartMB*1024*1024)

		inode.UnlockRange(0, size, true)
		inode.IsFlushing -= inode.fs.flags.MaxParallelParts
		inode.mu.Unlock()

		atomic.AddInt64(&inode.fs.activeFlushers, -1)
		inode.fs.WakeupFlusher()
	}()
}

func (inode *Inode) patchPart(partOffset, partSize uint64, bufs []*FileBuffer) {
	inode.LockRange(partOffset, partSize, true)
	inode.IsFlushing++
	atomic.AddInt64(&inode.fs.stats.flushes, 1)
	atomic.AddInt64(&inode.fs.activeFlushers, 1)

	go func() {
		inode.mu.Lock()
		inode.patchFromBuffers(bufs, partSize)

		inode.UnlockRange(partOffset, partSize, true)
		inode.IsFlushing--
		inode.mu.Unlock()

		atomic.AddInt64(&inode.fs.activeFlushers, -1)
		inode.fs.WakeupFlusher()
	}()
}

func (inode *Inode) patchFromBuffers(bufs []*FileBuffer, partSize uint64) {
	if len(bufs) == 0 {
		return
	}

	first, last := bufs[0], bufs[len(bufs)-1]
	offset, size := first.offset, last.offset+last.length-first.offset

	var bufsSize uint64
	for _, b := range bufs {
		bufsSize += b.length
	}
	contiguous := bufsSize == size

	// If bufs is a contiguous range of buffers then we can send them as PATCH immediately,
	// otherwise we need to read missing ranges first.
	var (
		reader    io.ReadSeeker
		dirtyBufs map[uint64]bool
	)
	if contiguous {
		dirtyBufs = make(map[uint64]bool)
		r := NewMultiReader()
		for _, buf := range bufs {
			dirtyBufs[buf.dirtyID] = true
			if !buf.zero {
				r.AddBuffer(buf.data)
			} else {
				r.AddZero(buf.length)
			}
		}
		reader = r
	} else {
		key := inode.FullName()
		_, err := inode.LoadRange(offset, size, 0, true)
		if err != nil {
			switch mapAwsError(err) {
			case syscall.ENOENT, syscall.ERANGE:
				s3Log.Warnf("File %s (inode %d) is deleted or resized remotely, discarding all local changes", key, inode.Id)
				inode.resetCache()
			default:
				log.Errorf("Failed to load range %d-%d of file %s (inode %d) to patch it: %s", offset, offset+size, key, inode.Id, err)
			}
			return
		}
		// File size or inode state may have been changed again, abort patch. These are local changes,
		// so we don't need to drop any cached state here.
		if inode.Attributes.Size < offset || inode.CacheState != ST_MODIFIED {
			log.Warnf("Local state of file %s (inode %d) changed, aborting patch", key, inode.Id)
			return
		}
		reader, dirtyBufs, err = inode.getMultiReader(offset, size)
		if err != nil {
			log.Errorf("File %s data in %v+%v is missing during PATCH attempt: %v", key, offset, size, err)
			return
		}
	}

	if ok := inode.sendPatch(offset, size, reader, partSize); !ok {
		return
	}

	inode.buffers.SetState(offset, size, dirtyBufs, BUF_CLEAN)
	if !inode.isStillDirty() {
		inode.SetCacheState(ST_CACHED)
	}
}

func (inode *Inode) sendPatch(offset, size uint64, r io.ReadSeeker, partSize uint64) bool {
	cloud, key := inode.cloud()
	if inode.oldParent != nil {
		_, key = inode.oldParent.cloud()
		key = appendChildName(key, inode.oldName)
	}
	log.Debugf("Patching range %d-%d of file %s (inode %d)", offset, offset+size, key, inode.Id)

	inode.mu.Unlock()
	inode.fs.addInflightChange(key)
	resp, err := cloud.PatchBlob(&PatchBlobInput{
		Key:            key,
		Offset:         offset,
		Size:           size,
		AppendPartSize: int64(partSize),
		Body:           r,
	})
	inode.fs.completeInflightChange(key)
	inode.mu.Lock()

	// File was deleted while we were flushing it
	if inode.CacheState == ST_DELETED {
		return false
	}

	inode.recordFlushError(err)
	if err != nil {
		switch mapAwsError(err) {
		case syscall.ENOENT, syscall.ERANGE:
			s3Log.Warnf("File %s (inode %d) is deleted or resized remotely, discarding all local changes", key, inode.Id)
			inode.resetCache()
		case syscall.EBUSY:
			s3Log.Warnf("Failed to patch range %d-%d of file %s (inode %d) due to concurrent updates", offset, offset+size, key, inode.Id)
			if inode.fs.flags.DropPatchConflicts {
				inode.discardChanges(offset, size)
			}
		default:
			log.Errorf("Failed to patch range %d-%d of file %s (inode %d): %s", offset, offset+size, key, inode.Id, err)
		}
		return false
	}

	log.Debugf("Succesfully patched range %d-%d of file %s (inode %d), etag: %s", offset, offset+size, key, inode.Id, NilStr(resp.ETag))
	inode.updateFromFlush(MaxUInt64(inode.knownSize, offset+size), resp.ETag, resp.LastModified, nil)
	return true
}

func (inode *Inode) discardChanges(offset, size uint64) {
	allocated := inode.buffers.RemoveRange(offset, size, nil)
	inode.fs.bufferPool.Use(allocated, true)
}

func (inode *Inode) resetStagedMultipartState() {
	if inode.mpu != nil {
		inode.mpu = nil
	}
	allocated := inode.buffers.RemoveRange(0, 0xffffffffffffffff, func(b *FileBuffer) bool {
		return b.state == BUF_FLUSHED_FULL || b.state == BUF_FLUSHED_CUT || b.state == BUF_FL_CLEARED || b.loading.Load()
	})
	inode.fs.bufferPool.Use(allocated, true)
	inode.hashLock.Lock()
	inode.hashInProgress = nil
	for _, part := range inode.pendingHashParts {
		part.cleanup()
	}
	inode.hashOffset = 0
	inode.pendingHashParts = nil
	inode.hashLock.Unlock()
	if inode.CacheState == ST_CACHED {
		inode.SetCacheState(ST_MODIFIED)
	}
	inode.forceFlush = true
}

func (inode *Inode) resetMultipartStateForRetry() {
	inode.mpu = nil
	inode.buffers.RevertFlushedToDirty()
	inode.hashLock.Lock()
	inode.hashInProgress = nil
	for _, part := range inode.pendingHashParts {
		part.cleanup()
	}
	inode.hashOffset = 0
	inode.pendingHashParts = nil
	inode.hashLock.Unlock()
	if inode.CacheState == ST_CACHED {
		inode.SetCacheState(ST_MODIFIED)
	}
	inode.forceFlush = true
	inode.recordFlushError(nil)
}

func (inode *Inode) isStillDirty() bool {
	if inode.userMetadataDirty != 0 || inode.oldParent != nil || inode.Attributes.Size != inode.knownSize {
		return true
	}
	return inode.buffers.AnyUnclean()
}

func (inode *Inode) resetCache() {
	// Drop all buffers including dirty ones
	allocated := inode.buffers.RemoveRange(0, 0xffffffffffffffff, nil)
	inode.fs.bufferPool.Use(allocated, true)
	// Also remove the cache file from disk, if present
	if inode.OnDisk {
		if inode.DiskCacheFD != nil {
			inode.DiskCacheFD.Close()
			inode.DiskCacheFD = nil
			inode.fs.diskFdQueue.DeleteFD(inode)
		}
		cacheFileName := inode.fs.flags.CachePath + "/" + inode.FullName()
		err := os.Remove(cacheFileName)
		if err != nil {
			log.Errorf("Couldn't remove %v: %v", cacheFileName, err)
		} else {
			inode.OnDisk = false
		}
	}

	// Clean up staged file if present
	if inode.StagedFile != nil {
		inode.fs.stagedFiles.Delete(inode.Id)
		inode.StagedFile.Cleanup()
		inode.StagedFile = nil
	}

	// And abort multipart upload, too
	if inode.mpu != nil {
		inode.abortMultipart()
	}
	inode.userMetadataDirty = 0
	inode.hashMetadataDirty = false
	inode.hashMetadataSync = false
	// The local bytes are gone, so the local size goes with them. A cached
	// inode that claims more bytes than its object has can never be read, and
	// a later append to it can never be flushed. The refresh below repairs
	// the size only if the object changed, so it cannot be left to that.
	// Cluster mode is left alone: it passes sizes between nodes without the
	// size of the object.
	if inode.dir == nil && !inode.fs.flags.ClusterMode {
		inode.Attributes.Size = inode.knownSize
	}
	inode.SetCacheState(ST_CACHED)
	// Invalidate metadata entry
	inode.SetAttrTime(time.Time{})
}

func (inode *Inode) abortMultipart() {
	cloud, key := inode.cloud()
	go func(mpu *MultipartBlobCommitInput) {
		_, abortErr := cloud.MultipartBlobAbort(mpu)
		if abortErr != nil {
			log.Warnf("Failed to abort multi-part upload of object %v: %v", key, abortErr)
		}
	}(inode.mpu)
	inode.mpu = nil
}

func (inode *Inode) flushSmallObject() {
	inode.mu.Lock()

	if inode.CacheState != ST_CREATED && inode.CacheState != ST_MODIFIED {
		inode.IsFlushing -= inode.fs.flags.MaxParallelParts
		atomic.AddInt64(&inode.fs.activeFlushers, -1)
		inode.fs.WakeupFlusher()
		inode.mu.Unlock()
		return
	}

	sz := inode.Attributes.Size
	inode.LockRange(0, sz, true)
	// abandon gives this flush up. The flusher looks at the inode again at
	// once, unless a flush error was recorded: then after the retry interval.
	abandon := func() {
		inode.UnlockRange(0, sz, true)
		inode.IsFlushing -= inode.fs.flags.MaxParallelParts
		atomic.AddInt64(&inode.fs.activeFlushers, -1)
		inode.fs.WakeupFlusher()
		inode.mu.Unlock()
	}

	if inode.CacheState == ST_MODIFIED {
		_, err := inode.LoadRange(0, sz, 0, true)
		mappedErr := mapAwsError(err)
		if mappedErr == syscall.EBUSY || mappedErr == syscall.ENOENT || mappedErr == syscall.ERANGE {
			// The source object changed, was deleted, or was resized remotely. The
			// cached version cannot be safely merged into that new generation.
			s3Log.Warnf("Conflict detected (inode %v): File %v changed, was deleted, or was resized remotely; discarding local changes", inode.Id, inode.FullName())
			inode.resetCache()
			abandon()
			return
		}
		if err != nil && inode.Attributes.Size == sz {
			// The rest of the object could not be read, and nothing changed
			// the file meanwhile. Retry like a failed upload does, after the
			// retry interval: an immediate retry fails the same way, and the
			// flusher would spin on this inode, one request per turn.
			log.Warnf("Failed to load small file %v (inode %v) to flush it: %v", inode.FullName(), inode.Id, err)
			inode.recordFlushError(err)
			abandon()
			return
		}
	}

	// Key may have been changed in between (if it was moved)
	cloud, key := inode.cloud()
	if inode.oldParent != nil {
		// In this case, modify it in the old place and move when we're done with modifications
		_, key = inode.oldParent.cloud()
		key = appendChildName(key, inode.oldName)
	}

	// File size may have been changed in between
	bufReader, bufIds, err := inode.getMultiReader(0, sz)
	if err != nil {
		if inode.Attributes.Size == sz {
			// The size did not change, so the file's bytes are not all in
			// memory and the next attempt would find the same.
			log.Errorf("BUG: Failed to get MultiReader for small file %v (inode %v, %v bytes): %v", key, inode.Id, sz, err)
			inode.recordFlushError(err)
		}
		abandon()
		return
	}

	hashedBeforeUpload := false
	if inode.shouldHashFlushedFile(sz) {
		hasher := sha256.New()
		if _, err := io.Copy(hasher, bufReader); err != nil {
			log.Warnf("Failed to hash small file %v before upload: %v", key, err)
		} else if _, err := bufReader.Seek(0, io.SeekStart); err != nil {
			log.Warnf("Failed to rewind small file %v after hashing: %v", key, err)
		} else {
			hash := hex.EncodeToString(hasher.Sum(nil))
			if inode.userMetadata == nil {
				inode.userMetadata = make(map[string][]byte)
			}
			inode.userMetadata[inode.fs.flags.HashAttr] = []byte(hash)
			hashedBeforeUpload = true
		}
	}

	params := &PutBlobInput{
		Key:         key,
		Body:        bufReader,
		Size:        PUInt64(uint64(bufReader.Len())),
		ContentType: inode.fs.flags.GetMimeType(inode.FullName()),
	}
	if inode.userMetadataDirty != 0 || hashedBeforeUpload {
		params.Metadata = escapeMetadata(inode.userMetadata)
		inode.userMetadataDirty = 0
	}

	if inode.mpu != nil {
		// Abort and forget abort multipart upload, because otherwise we may
		// not be able to proceed to rename - it waits until inode.mpu == nil
		inode.abortMultipart()
	}

	inode.mu.Unlock()
	inode.fs.addInflightChange(key)
	resp, err := cloud.PutBlob(params)
	inode.fs.completeInflightChange(key)
	inode.mu.Lock()

	inode.recordFlushError(err)
	if err != nil {
		log.Warnf("Failed to flush small file %v: %v", key, err)
		if params.Metadata != nil {
			inode.userMetadataDirty = 2
		}
	} else {
		log.Debugf("Flushed small file %v (inode %v): etag=%v, size=%v", key, inode.Id, NilStr(resp.ETag), sz)

		inode.buffers.SetState(0, sz, bufIds, BUF_CLEAN)
		inode.updateFromFlush(sz, resp.ETag, resp.LastModified, resp.StorageClass)
		if params.Metadata != nil && inode.fs.flags.HashAttr != "" && inode.userMetadata != nil &&
			len(inode.userMetadata[inode.fs.flags.HashAttr]) > 0 {
			inode.hashMetadataDirty = false
			inode.hashMetadataSync = false
		}
		if inode.CacheState == ST_CREATED || inode.CacheState == ST_MODIFIED {
			if !inode.isStillDirty() {
				inode.SetCacheState(ST_CACHED)
			} else {
				inode.SetCacheState(ST_MODIFIED)
			}
		}

		if !hashedBeforeUpload {
			// Compute hash of file and store it in user metadata.
			// If the hash was added to the initial PutObject metadata above,
			// avoid an extra metadata self-copy.
			err = inode.finalizeAndHash()
			if err != nil {
				log.Warnf("Failed to finalize and hash object %v: %v", key, err)
			}
		}

		inode.queueCacheThroughAfterFlushLocked()
	}

	inode.UnlockRange(0, sz, true)
	inode.IsFlushing -= inode.fs.flags.MaxParallelParts
	atomic.AddInt64(&inode.fs.activeFlushers, -1)
	inode.fs.WakeupFlusher()
	inode.mu.Unlock()
}

func (inode *Inode) copyUnmodifiedParts(numParts uint64) (err error) {
	maxMerge := inode.fs.flags.MaxMergeCopyMB * 1024 * 1024

	// First collect ranges to be unaffected by sudden parallel changes
	var ranges []uint64
	var startPart, endPart uint64
	var startOffset, endOffset uint64
	for i := uint64(0); i < numParts; i++ {
		partOffset, partSize := inode.fs.partRange(i)
		partEnd := partOffset + partSize
		if partEnd > inode.Attributes.Size {
			partEnd = inode.Attributes.Size
		}
		if inode.mpu.Parts[i] == nil {
			if endPart == 0 {
				startPart, startOffset = i, partOffset
			}
			endPart, endOffset = i+1, partEnd
			if endOffset-startOffset >= maxMerge {
				ranges = append(ranges, startPart, startOffset, endOffset-startOffset)
				startPart, endPart = 0, 0
			}
		} else if endPart != 0 {
			ranges = append(ranges, startPart, startOffset, endOffset-startOffset)
			endPart = 0
		}
	}
	if endPart != 0 {
		ranges = append(ranges, startPart, startOffset, endOffset-startOffset)
	}
	if len(ranges) > 0 {
		cloud, key := inode.cloud()
		if inode.oldParent != nil {
			// Modify the object in the old place, move it when we're done with modifications
			_, key = inode.oldParent.cloud()
			key = appendChildName(key, inode.oldName)
		}
		mpu := inode.mpu
		guard := make(chan int, inode.fs.flags.MaxParallelCopy)
		var wg sync.WaitGroup
		var errMu sync.Mutex
		setErr := func(newErr error) {
			if newErr == nil {
				return
			}
			errMu.Lock()
			if err == nil {
				err = newErr
			}
			errMu.Unlock()
		}
		getErr := func() error {
			errMu.Lock()
			defer errMu.Unlock()
			return err
		}
		inode.mu.Unlock()
		for i := 0; i < len(ranges); i += 3 {
			if getErr() != nil {
				break
			}
			guard <- i
			wg.Add(1)
			go func(partNum, offset, size uint64) {
				inode.mu.Lock()
				if inode.mpu == nil {
					// Upload was canceled (file deleted)
					inode.mu.Unlock()
					setErr(syscall.ENOENT)
				} else {
					inode.mu.Unlock()
					log.Debugf("Copying unmodified range %v-%v MB of object %v",
						offset/1024/1024, (offset+size+1024*1024-1)/1024/1024, key)
					resp, requestErr := cloud.MultipartBlobCopy(&MultipartBlobCopyInput{
						Commit:     mpu,
						PartNumber: uint32(partNum + 1),
						CopySource: key,
						Offset:     offset,
						Size:       size,
					})
					if requestErr != nil {
						log.Warnf("Failed to copy unmodified range %v-%v MB of object %v: %v",
							offset/1024/1024, (offset+size+1024*1024-1)/1024/1024, key, requestErr)
						setErr(requestErr)
					} else {
						mpu.Parts[partNum] = resp.PartId
					}
				}
				wg.Done()
				<-guard
			}(uint64(ranges[i]), uint64(ranges[i+1]), uint64(ranges[i+2]))
		}
		wg.Wait()
		err = getErr()
		inode.mu.Lock()
	}
	return
}

// LOCKS_REQUIRED(inode.mu)
func (inode *Inode) flushPart(part uint64) {
	partOffset, partSize := inode.fs.partRange(part)
	partFullSize := partSize

	cloud, key := inode.cloud()
	if inode.oldParent != nil {
		// Always apply modifications before moving
		_, key = inode.oldParent.cloud()
		key = appendChildName(key, inode.oldName)
	}
	log.Debugf("Flushing part %v (%v-%v MB) of %v", part, partOffset/1024/1024, (partOffset+partSize)/1024/1024, key)

	// Last part may be shorter
	if inode.Attributes.Size < partOffset+partSize {
		partSize = inode.Attributes.Size - partOffset
	}

	// Load part from the server if we have to read-modify-write it
	// Skip RMW for new files that don't exist on the server yet (knownETag is empty)
	// Also skip if this is a renamed file that was originally created locally (oldParent + empty knownETag)
	if inode.CacheState == ST_MODIFIED && inode.knownETag != "" {
		// Ignore memory limit to not produce a deadlock when we need to free some memory
		// by flushing objects, but we can't flush a part without allocating more memory
		// for read-modify-write...
		_, err := inode.LoadRange(partOffset, partSize, 0, true)
		if err == syscall.ESPIPE {
			// Part is partly evicted, we can't flush it
			log.Warnf("Could not flush part %v (%v-%v) of object %v because it's partly evicted", part, partOffset, partSize, key)
			return
		}
		mappedErr := mapAwsError(err)
		if mappedErr == syscall.EBUSY || mappedErr == syscall.ENOENT || mappedErr == syscall.ERANGE {
			// The source object changed, was deleted, or was resized remotely. The
			// cached version cannot be safely merged into that new generation.
			s3Log.Warnf("Conflict detected (inode %v): File %v changed, was deleted, or was resized remotely; discarding local changes", inode.Id, inode.FullName())
			inode.resetCache()
			return
		}
		if err != nil {
			// Retry after the retry interval, like a failed upload: the
			// flusher would otherwise come straight back and read again.
			log.Warnf("Failed to load part %v of object %v to flush it: %v", part, key, err)
			inode.recordFlushError(err)
			return
		}
		// File size may have been changed again
		if inode.Attributes.Size <= partOffset || inode.CacheState != ST_MODIFIED {
			// Abort flush
			return
		}
		if inode.Attributes.Size < partOffset+partSize {
			partSize = inode.Attributes.Size - partOffset
		}
	}

	if inode.mpu == nil {
		// Multipart upload was canceled in the meantime => don't flush
		return
	}

	if err := inode.loadDiskBackedBuffers(partOffset, partSize); err != nil {
		log.Warnf("Failed to load disk-backed buffers for part %v (%v-%v) of object %v: %v", part, partOffset, partOffset+partSize, key, err)
		return
	}

	// Finally upload it
	bufReader, bufIds, err := inode.getMultiReader(partOffset, partSize)
	if err != nil {
		log.Errorf("BUG: Failed to get MultiReader for flushed part %v (%v-%v) of object %v: %v", part, partOffset, partSize, key, err)
		return
	}

	bufLen := bufReader.Len()
	source, err := inode.multipartPartSource(bufReader, key, part)
	if err != nil {
		log.Errorf("BUG: Failed to prepare upload source for part %v (%v-%v) of object %v: %v", part, partOffset, partSize, key, err)
		return
	}

	partInput := MultipartBlobAddInput{
		Commit:     inode.mpu,
		PartNumber: uint32(part + 1),
		Body:       source.body,
		Size:       bufLen,
		Offset:     partOffset,
	}
	inode.mu.Unlock()
	resp, err := cloud.MultipartBlobAdd(&partInput)
	inode.mu.Lock()
	hashPath := ""
	if err == nil && source.path != "" {
		hashPath = source.KeepPathForHash()
	}
	if closeErr := source.Close(); closeErr != nil && err == nil {
		err = closeErr
		if hashPath != "" {
			_ = os.Remove(hashPath)
			hashPath = ""
		}
	}

	if inode.CacheState == ST_DELETED {
		// File was deleted while we were flushing it
		if hashPath != "" {
			_ = os.Remove(hashPath)
		}
		return
	}
	inode.recordFlushError(err)
	if err != nil {
		log.Warnf("Failed to flush part %v of object %v: %v", part, key, err)

		if isNoSuchUploadError(err) {
			if inode.StagedFile != nil {
				s3Log.Warnf("Conflict detected (inode %v): Multipart upload of staged file %v is aborted remotely, preserving staged data for retry", inode.Id, inode.FullName())
				inode.resetStagedMultipartState()
			} else {
				s3Log.Warnf("Multipart upload for file %v disappeared while flushing part %v; preserving local data and restarting upload", inode.FullName(), part)
				inode.resetMultipartStateForRetry()
			}
		} else if mappedErr := mapAwsError(err); mappedErr == syscall.ENOENT {
			// Multipart upload is deleted
			s3Log.Warnf("Conflict detected (inode %v): Multipart upload of file %v is aborted remotely, discarding local changes", inode.Id, inode.FullName())
			inode.resetCache()
		}
	} else {
		if inode.mpu != nil {
			// It could become nil if the file was deleted remotely in the meantime
			inode.mpu.Parts[part] = resp.PartId
		}
		doneState := BUF_FLUSHED_FULL
		if bufLen < partFullSize || part == 0 {
			// Do not evict modified header (first part)
			doneState = BUF_FLUSHED_CUT
		}
		log.Debugf("Flushed part %v of object %v", part, key)

		// Only hash in chunks if this multipart upload needs content-hash metadata.
		if inode.mpu != nil && inode.shouldHashFlushedFile(inode.Attributes.Size) {
			if hashPath != "" {
				err = inode.hashFlushedPartFile(partOffset, partSize, hashPath)
			} else {
				err = inode.hashFlushedPartReader(partOffset, partSize, bufReader)
			}
			if err != nil {
				log.Warnf("Failed to hash flushed part %v of object %v: %v", part, key, err)
			}
		} else if hashPath != "" {
			_ = os.Remove(hashPath)
		}

		inode.buffers.SetState(partOffset, partSize, bufIds, doneState)
	}
}

// LOCKS_REQUIRED(inode.mu)
func (inode *Inode) completeMultipart() {
	// Server-side copy unmodified parts
	if inode.mpu == nil {
		// Multipart upload was canceled in the meantime (by a parallel conflict) => do not complete
		return
	}
	finalSize := inode.Attributes.Size
	numParts := inode.fs.partNum(finalSize)
	numPartOffset, _ := inode.fs.partRange(numParts)
	if numPartOffset < finalSize {
		numParts++
	}
	err := inode.copyUnmodifiedParts(numParts)
	if !(inode.CacheState == ST_CREATED || inode.CacheState == ST_MODIFIED) {
		// State changed, abort this flush (even if we get ENOENT)
		return
	}
	if isNoSuchUploadError(err) && inode.StagedFile != nil {
		inode.recordFlushError(err)
		s3Log.Warnf("Conflict detected (inode %v): Multipart upload of staged file %v is aborted remotely, preserving staged data for retry", inode.Id, inode.FullName())
		inode.resetStagedMultipartState()
		return
	}
	if isNoSuchUploadError(err) {
		s3Log.Warnf("Multipart upload for file %v disappeared before completion; preserving local data and restarting upload", inode.FullName())
		inode.resetMultipartStateForRetry()
		return
	}
	mappedErr := mapAwsError(err)
	if mappedErr == syscall.EBUSY || mappedErr == syscall.ENOENT || mappedErr == syscall.ERANGE {
		// The source object changed, was deleted, or was resized remotely. The
		// cached version cannot be safely merged into that new generation.
		s3Log.Warnf("Conflict detected (inode %v): File %v changed, was deleted, or was resized remotely; discarding local changes", inode.Id, inode.FullName())
		inode.resetCache()
		return
	}
	inode.recordFlushError(err)
	if err != nil || inode.CacheState != ST_CREATED && inode.CacheState != ST_MODIFIED ||
		inode.mpu == nil {
		// Error, or already flushed, or conflict => do not complete
		return
	}
	inode.commitMultipartUpload(numParts, finalSize)
}

func (inode *Inode) commitMultipartUpload(numParts, finalSize uint64) {
	cloud, key := inode.cloud()
	if inode.oldParent != nil {
		// Always apply modifications before moving
		_, key = inode.oldParent.cloud()
		key = appendChildName(key, inode.oldName)
	}
	// Finalize the upload
	mpu := inode.mpu
	mpu.NumParts = uint32(numParts)
	mpu.Size = &finalSize
	inode.mu.Unlock()
	inode.fs.addInflightChange(key)
	resp, err := cloud.MultipartBlobCommit(mpu)
	inode.fs.completeInflightChange(key)
	inode.mu.Lock()
	if inode.mpu != mpu || inode.CacheState != ST_CREATED && inode.CacheState != ST_MODIFIED {
		// Already flushed or conflict => do not complete
		return
	}
	inode.recordFlushError(err)
	if err != nil {
		log.Warnf("Failed to finalize multi-part upload of object %v: %v", key, err)
		if isNoSuchUploadError(err) {
			if inode.StagedFile != nil {
				s3Log.Warnf("Conflict detected (inode %v): Multipart upload of staged file %v is aborted remotely, preserving staged data for retry", inode.Id, inode.FullName())
				inode.resetStagedMultipartState()
			} else {
				s3Log.Warnf("Multipart upload for file %v disappeared during completion; preserving local data and restarting upload", inode.FullName())
				inode.resetMultipartStateForRetry()
			}
			return
		}
		if inode.mpu != nil && inode.mpu.Metadata != nil {
			inode.userMetadataDirty = 2
		}
	} else {
		log.Debugf("Finalized multi-part upload of object %v: etag=%v, size=%v", key, NilStr(resp.ETag), finalSize)

		if inode.userMetadataDirty == 1 {
			inode.userMetadataDirty = 0
		}

		inode.updateFromFlush(finalSize, resp.ETag, resp.LastModified, resp.StorageClass)
		if inode.mpu != nil && inode.mpu.Metadata != nil && inode.fs.flags.HashAttr != "" &&
			inode.userMetadata != nil && len(inode.userMetadata[inode.fs.flags.HashAttr]) > 0 {
			inode.hashMetadataDirty = false
			inode.hashMetadataSync = false
		}

		// Compute hash of file and store it in user metadata
		err := inode.finalizeAndHash()
		if err != nil {
			log.Warnf("Failed to finalize and hash object %v: %v", key, err)
		}

		// If cache through mode is enabled, immediately cache the file in the external cache.
		// Staged writes enqueue after SyncFile succeeds so the cache worker can read
		// the local staged source instead of fetching the object back from S3.
		inode.queueCacheThroughAfterFlushLocked()

		inode.mpu = nil
		inode.buffers.SetFlushedClean()

		if inode.CacheState == ST_CREATED || inode.CacheState == ST_MODIFIED {
			if !inode.isStillDirty() {
				inode.SetCacheState(ST_CACHED)
			} else {
				inode.SetCacheState(ST_MODIFIED)
			}
		}
	}
}

func (inode *Inode) finalizeAndHash() error {
	log.Debugf("Called finalizeAndHash: %s", inode.FullName())

	if !inode.shouldHashFlushedFile(inode.Attributes.Size) {
		return nil
	}

	// If this was a multipart upload, use the incremental hash
	if inode.mpu != nil && inode.hashInProgress != nil {
		inode.hashLock.Lock()
		defer inode.hashLock.Unlock()

		hash, err := inode.waitForHashToComplete(inode.Attributes.Size)
		if err != nil {
			return err
		}

		log.Debugf("Computed and stored hash of file '%s': %s", inode.FullName(), hash)
		if inode.userMetadata == nil {
			inode.userMetadata = make(map[string][]byte)
		}

		inode.userMetadata[inode.fs.flags.HashAttr] = []byte(hash)
		inode.hashMetadataDirty = true
		inode.sendHashUpdateMeta()

		return nil
	}

	// For small files, just hash the whole file at once (we're already locking the range so no evictions can happen before this call)
	reader, _, err := inode.getMultiReader(0, inode.Attributes.Size)
	if err != nil {
		return err
	}

	hasher := sha256.New()
	if _, err := io.Copy(hasher, reader); err != nil {
		return err
	}
	hash := hex.EncodeToString(hasher.Sum(nil))

	log.Debugf("Computed and stored hash of file '%s': %s", inode.FullName(), hash)
	if inode.userMetadata == nil {
		inode.userMetadata = make(map[string][]byte)
	}

	inode.userMetadata[inode.fs.flags.HashAttr] = []byte(hash)
	inode.hashMetadataDirty = true
	inode.sendHashUpdateMeta()

	return nil
}

func (inode *Inode) shouldHashFlushedFile(size uint64) bool {
	if inode.isDir() {
		return false
	}
	if inode.fs.flags.HashAttr == "" {
		return false
	}
	return size >= inode.fs.flags.MinFileSizeForHashKB*1024
}

// LOCKS_REQUIRED(inode.mu)
func (inode *Inode) queueCacheThroughAfterFlushLocked() {
	if !inode.fs.flags.CacheThroughModeEnabled || inode.fs.flags.ExternalCacheClient == nil || inode.StagedFile != nil {
		return
	}
	if inode.fs.flags.HashAttr == "" || inode.userMetadata == nil {
		return
	}
	if len(inode.userMetadata[inode.fs.flags.HashAttr]) == 0 {
		return
	}
	inode.fs.CacheFileInExternalCacheFromObjectLocked(inode)
}

func (inode *Inode) dropCleanBuffersAfterExternalCacheStore(hash string) {
	inode.mu.Lock()
	if inode.userMetadata == nil || string(inode.userMetadata[inode.fs.flags.HashAttr]) != hash || inode.StagedFile != nil || inode.buffers.AnyUnclean() {
		inode.mu.Unlock()
		return
	}
	size := inode.Attributes.Size
	allocated := inode.buffers.RemoveRange(0, size, func(b *FileBuffer) bool {
		return b.state == BUF_CLEAN && !b.loading.Load() && !inode.IsRangeLocked(b.offset, b.length, false)
	})
	inode.mu.Unlock()

	if allocated != 0 {
		inode.fs.bufferPool.Use(allocated, true)
		log.Debugf("geesefs external cache store dropped clean buffers: path=%q hash=%q size=%d freed=%d", inode.FullName(), hash, size, -allocated)
	}
}

func (inode *Inode) updateFromFlush(size uint64, etag *string, lastModified *time.Time, storageClass *string) {
	if etag != nil {
		inode.s3Metadata["etag"] = []byte(*etag)
	}
	if storageClass != nil {
		inode.s3Metadata["storage-class"] = []byte(*storageClass)
	}
	if lastModified != nil {
		inode.Attributes.Ctime = *lastModified
	}
	inode.knownSize = size
	inode.knownETag = *etag
	inode.SetAttrTime(time.Now())
}

func (inode *Inode) SyncFile() (err error) {
	inode.logFuse("SyncFile")

	// Keep triggering flushes until the file is clean
	for {
		inode.mu.Lock()

		// Check if we're done
		if inode.CacheState <= ST_DEAD {
			inode.mu.Unlock()
			break
		}

		// Return any flush error
		if inode.flushError != nil {
			err = inode.flushError
			inode.mu.Unlock()
			break
		}

		// Check if already clean
		if inode.IsFlushing == 0 && !inode.isStillDirty() {
			inode.mu.Unlock()
			break
		}

		// Mark for forced flush
		inode.forceFlush = true
		inode.mu.Unlock()

		// Trigger flush without holding the lock
		inode.TryFlush(MAX_FLUSH_PRIORITY)
		inode.fs.WakeupFlusher()

		// Wait a bit before checking again
		time.Sleep(10 * time.Millisecond)
	}

	inode.logFuse("Done SyncFile")
	return
}

func (inode *Inode) SetAttributes(size *uint64, mode *os.FileMode,
	mtime *time.Time, uid *uint32, gid *uint32) (err error) {

	if inode.Parent == nil {
		// chmod/chown on the root directory of mountpoint is not supported
		return syscall.ENOTSUP
	}

	fs := inode.fs

	if size != nil || mode != nil || mtime != nil || uid != nil || gid != nil {
		inode.mu.Lock()
		if inode.CacheState == ST_DELETED || inode.CacheState == ST_DEAD {
			// Oops, it's a deleted file. We don't support changing invisible files
			inode.mu.Unlock()
			return syscall.ENOENT
		}
	}

	modified := false

	if size != nil && inode.Attributes.Size != *size {
		if *size > fs.getMaxFileSize() {
			// File size too large
			log.Warnf(
				"Maximum file size exceeded when trying to truncate %v to %v bytes",
				inode.FullName(), *size,
			)
			inode.mu.Unlock()
			return syscall.EFBIG
		}
		if stagedFile := inode.StagedFile; stagedFile != nil {
			stagedFile.mu.Lock()
			if stagedFile.FD == nil || stagedFile.cleanupPending {
				stagedFile.mu.Unlock()
				inode.mu.Unlock()
				return syscall.EAGAIN
			}
			if err := stagedFile.FD.Truncate(int64(*size)); err != nil {
				stagedFile.mu.Unlock()
				inode.mu.Unlock()
				return err
			}
			stagedFile.generation++
			stagedFile.awaitingRemoteRename = false
			stagedFile.shouldFlush = true
			stagedFile.lastWriteAt = time.Now()
			stagedFile.mu.Unlock()
			inode.ResizeStagedUnlocked(*size)
		} else {
			inode.ResizeUnlocked(*size, true)
		}
		modified = true
	}

	if mode != nil {
		m, err := inode.setFileMode(*mode)
		if err != nil {
			inode.mu.Unlock()
			return err
		}
		modified = modified || m
	}

	if mtime != nil && fs.flags.EnableMtime && inode.Attributes.Mtime != *mtime {
		inode.Attributes.Mtime = *mtime
		err = inode.setUserMeta(fs.flags.MtimeAttr, []byte(fmt.Sprintf("%d", inode.Attributes.Mtime.Unix())))
		if err != nil {
			inode.mu.Unlock()
			return err
		}
		modified = true
	}

	if uid != nil && fs.flags.EnablePerms && inode.Attributes.Uid != *uid {
		inode.Attributes.Uid = *uid
		if inode.Attributes.Uid != fs.flags.Uid {
			err = inode.setUserMeta(fs.flags.UidAttr, []byte(fmt.Sprintf("%d", inode.Attributes.Uid)))
		} else {
			err = inode.setUserMeta(fs.flags.UidAttr, nil)
		}
		if err != nil {
			inode.mu.Unlock()
			return err
		}
		modified = true
	}

	if gid != nil && fs.flags.EnablePerms && inode.Attributes.Gid != *gid {
		inode.Attributes.Gid = *gid
		if inode.Attributes.Gid != fs.flags.Gid {
			err = inode.setUserMeta(fs.flags.GidAttr, []byte(fmt.Sprintf("%d", inode.Attributes.Gid)))
		} else {
			err = inode.setUserMeta(fs.flags.GidAttr, nil)
		}
		if err != nil {
			inode.mu.Unlock()
			return err
		}
		modified = true
	}

	if modified && inode.CacheState == ST_CACHED {
		inode.SetCacheState(ST_MODIFIED)
		inode.fs.WakeupFlusher()
	}

	if size != nil || mode != nil || mtime != nil || uid != nil || gid != nil {
		inode.mu.Unlock()
	}

	return
}
