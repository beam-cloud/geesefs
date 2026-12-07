package core

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jacobsa/fuse/fuseops"
	"github.com/yandex-cloud/geesefs/core/cfg"
)

// fakeObject is the one object the tests below work on, kept the way an object
// store keeps it: the last upload it received wins.
type fakeObject struct {
	mu      sync.Mutex
	content []byte
	uploads []string
	gets    []GetBlobInput
}

func (o *fakeObject) put(param *PutBlobInput) (*PutBlobOutput, error) {
	body, err := io.ReadAll(param.Body)
	if err != nil {
		return nil, err
	}
	o.mu.Lock()
	o.content = body
	o.uploads = append(o.uploads, string(body))
	o.mu.Unlock()
	now := time.Now()
	return &PutBlobOutput{ETag: PString(fakeETag(body)), LastModified: &now}, nil
}

func (o *fakeObject) get(param *GetBlobInput) (*GetBlobOutput, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.gets = append(o.gets, *param)
	etag := fakeETag(o.content)
	if param.IfMatch != nil && *param.IfMatch != etag {
		return nil, syscall.EBUSY
	}
	end := param.Start + param.Count
	if param.Count == 0 {
		// No Range header: the whole object.
		end = uint64(len(o.content))
	}
	if param.Start > uint64(len(o.content)) || end > uint64(len(o.content)) {
		return nil, syscall.ERANGE
	}
	return &GetBlobOutput{
		Body: io.NopCloser(bytes.NewReader(o.content[param.Start:end])),
		HeadBlobOutput: HeadBlobOutput{BlobItemOutput: BlobItemOutput{
			Key: &param.Key, ETag: &etag, Size: uint64(len(o.content)), Metadata: map[string]*string{},
		}},
	}, nil
}

func (o *fakeObject) seen() (uploads []string, gets []GetBlobInput) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]string(nil), o.uploads...), append([]GetBlobInput(nil), o.gets...)
}

func fakeETag(content []byte) string {
	return fmt.Sprintf("etag-%d-%x", len(content), content)
}

// newFSWithUploadedFile returns a mount configured like a worker's volume
// mount (staged writes, fsync on close) holding one file that is in the
// object store with the given content and cached nowhere.
func newFSWithUploadedFile(t *testing.T, backend StorageBackend, content []byte) (*GoofysFuse, *Inode) {
	t.Helper()
	flags := cfg.DefaultFlags()
	flags.HashAttr = ""
	flags.FsyncOnClose = true
	flags.StagedWriteModeEnabled = true
	flags.StagedWritePath = t.TempDir()
	fs := newUnitFS(flags)
	fs.inodes = make(map[fuseops.InodeID]*Inode)
	fs.fileHandles = make(map[fuseops.HandleID]*FileHandle)
	fs.nextHandleID = 1
	root := newRootWithBackend(fs, backend)
	fs.inodes[root.Id] = root

	inode := NewInode(fs, root, "notes.txt")
	inode.Id = 2
	inode.SetCacheState(ST_CACHED)
	inode.Attributes.Size = uint64(len(content))
	inode.knownSize = uint64(len(content))
	inode.knownETag = fakeETag(content)
	root.insertChild(inode)
	fs.inodes[inode.Id] = inode
	return NewGoofysFuse(fs), inode
}

// appendToFile is `echo -n data >> file`: open, one write at the end, close.
func appendToFile(t *testing.T, fuseFS *GoofysFuse, inode *Inode, data string) error {
	t.Helper()
	ctx := context.Background()
	open := &fuseops.OpenFileOp{Inode: inode.Id, OpenFlags: syscall.O_WRONLY | syscall.O_APPEND}
	if err := fuseFS.OpenFile(ctx, open); err != nil {
		t.Fatal(err)
	}
	inode.mu.Lock()
	end := inode.Attributes.Size
	inode.mu.Unlock()
	write := &fuseops.WriteFileOp{Inode: inode.Id, Handle: open.Handle, Offset: int64(end), Data: []byte(data)}
	if err := fuseFS.WriteFile(ctx, write); err != nil {
		t.Fatal(err)
	}
	return fuseFS.ReleaseFileHandle(ctx, &fuseops.ReleaseFileHandleOp{Handle: open.Handle})
}

func waitForNoRangeLocks(t *testing.T, inode *Inode) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		inode.mu.Lock()
		locked := len(inode.readRanges)
		inode.mu.Unlock()
		if locked == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d ranges of the inode stayed locked", locked)
		}
		time.Sleep(time.Millisecond)
	}
}

// `: > file; echo one >> file; echo two >> file` on a file that is already in
// the object store. Emptying it with no handle open starts an upload of the
// empty file. The first append is a whole new generation and is staged, and
// its close uploads it. That upload has to wait for the empty one: sent at
// the same time, the two finish in any order, the object store keeps the one
// it received last and the inode the size and ETag of the one answered last.
func TestStagedUploadWaitsForEarlierUploadOfSameObject(t *testing.T) {
	object := &fakeObject{content: []byte("old\n")}
	emptyUploadReceived := make(chan struct{})
	answerEmptyUpload := make(chan struct{})
	var answerOnce sync.Once
	t.Cleanup(func() { answerOnce.Do(func() { close(answerEmptyUpload) }) })

	backend := &TestBackend{GetBlobFunc: object.get}
	backend.PutBlobFunc = func(param *PutBlobInput) (*PutBlobOutput, error) {
		resp, err := object.put(param)
		if uploads, _ := object.seen(); err == nil && len(uploads) == 1 {
			close(emptyUploadReceived)
			<-answerEmptyUpload
		}
		return resp, err
	}
	fuseFS, inode := newFSWithUploadedFile(t, backend, object.content)

	// truncate(2), and what open(O_TRUNC) does before it opens the file.
	if err := inode.SetAttributes(PUInt64(0), nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !inode.TryFlush(MAX_FLUSH_PRIORITY) {
		t.Fatal("the flusher did not pick up the emptied file")
	}
	select {
	case <-emptyUploadReceived:
	case <-time.After(time.Second):
		t.Fatal("the emptied file was not uploaded")
	}

	closed := make(chan error, 1)
	go func() { closed <- appendToFile(t, fuseFS, inode, "one\n") }()
	select {
	case err := <-closed:
		uploads, _ := object.seen()
		t.Fatalf("close returned (%v) with the earlier upload of the object unanswered; uploads so far: %q", err, uploads)
	case <-time.After(20 * syncStagedFileWait):
	}
	if uploads, _ := object.seen(); len(uploads) != 1 {
		t.Fatalf("uploads while the earlier upload was unanswered = %q, want only the empty one", uploads)
	}

	answerOnce.Do(func() { close(answerEmptyUpload) })
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("close = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("close did not return after the earlier upload was answered")
	}
	waitForInodeFlushes(t, inode, 0)

	inode.mu.Lock()
	size, knownSize, knownETag, state := inode.Attributes.Size, inode.knownSize, inode.knownETag, inode.CacheState
	inode.mu.Unlock()
	if size != 4 || knownSize != 4 || knownETag != fakeETag([]byte("one\n")) || state != ST_CACHED {
		t.Fatalf("after the rewrite: size=%d knownSize=%d knownETag=%q state=%d, want 4, 4, the ETag of the rewrite, cached",
			size, knownSize, knownETag, state)
	}

	// The second append changes part of an existing file, so it is buffered,
	// and its flush reads the rest of the file back first.
	if err := appendToFile(t, fuseFS, inode, "two\n"); err != nil {
		t.Fatalf("second append: close = %v", err)
	}
	waitForInodeFlushes(t, inode, 0)
	uploads, gets := object.seen()
	if want := []string{"", "one\n", "one\ntwo\n"}; fmt.Sprint(uploads) != fmt.Sprint(want) {
		t.Fatalf("uploads = %q, want %q", uploads, want)
	}
	if len(gets) != 1 || gets[0].Start != 0 || gets[0].Count != 4 {
		t.Fatalf("reads = %+v, want one read of bytes 0-4", gets)
	}
}

// An inode whose file is longer than its object, with the difference cached
// nowhere, is what an answer to an older, shorter upload used to leave behind.
// An append to such a file can never be flushed: the bytes before it exist
// nowhere. The flush used to ask for the empty range that is left once the
// request is cut to the object's size, which is a request for the whole
// object, fail without recording an error, and be started again at once.
func TestFlushOfFileLongerThanItsObjectSendsNoRequest(t *testing.T) {
	object := &fakeObject{}
	backend := &TestBackend{GetBlobFunc: object.get, PutBlobFunc: object.put}
	_, inode := newFSWithUploadedFile(t, backend, nil)

	inode.mu.Lock()
	inode.Attributes.Size = 8
	inode.buffers.Add(4, []byte("two\n"), BUF_DIRTY, true)
	inode.SetCacheState(ST_MODIFIED)
	inode.mu.Unlock()

	if !inode.TryFlush(MAX_FLUSH_PRIORITY) {
		t.Fatal("the flusher did not pick up the modified file")
	}
	waitForInodeFlushes(t, inode, 0)
	waitForNoRangeLocks(t, inode)

	uploads, gets := object.seen()
	if len(gets) != 0 || len(uploads) != 0 {
		t.Fatalf("requests: reads=%+v uploads=%q, want none", gets, uploads)
	}
	inode.mu.Lock()
	size, knownSize, state, dirty := inode.Attributes.Size, inode.knownSize, inode.CacheState, inode.buffers.AnyUnclean()
	inode.mu.Unlock()
	if size != 0 || knownSize != 0 || state != ST_CACHED || dirty {
		t.Fatalf("after the flush: size=%d knownSize=%d state=%d dirty=%v, want the empty object's view: 0, 0, cached, clean",
			size, knownSize, state, dirty)
	}
	if inode.TryFlush(MAX_FLUSH_PRIORITY) {
		t.Fatal("the file was flushed again")
	}
}

// The same inode, read instead of appended to.
func TestReadOfFileLongerThanItsObjectSendsNoRequest(t *testing.T) {
	object := &fakeObject{}
	backend := &TestBackend{GetBlobFunc: object.get}
	_, inode := newFSWithUploadedFile(t, backend, nil)
	inode.mu.Lock()
	inode.Attributes.Size = 4
	inode.mu.Unlock()

	fh := NewFileHandle(inode)
	if _, _, err := fh.ReadFile(0, 4); mapAwsError(err) != syscall.ERANGE {
		t.Fatalf("read of bytes the object lacks = %v, want ERANGE", err)
	}
	if _, gets := object.seen(); len(gets) != 0 {
		t.Fatalf("reads sent = %+v, want none", gets)
	}
	inode.mu.Lock()
	size := inode.Attributes.Size
	inode.mu.Unlock()
	if size != 0 {
		t.Fatalf("size after the failed read = %d, want the object's 0", size)
	}
	if _, n, err := fh.ReadFile(0, 4); n != 0 || err != nil {
		t.Fatalf("next read = %d bytes, %v; want end of file", n, err)
	}
}

// GetBlob sends no Range header for a count of zero, so a request for an
// empty range fetches the whole object.
func TestLoadFromServerRequestsOnlyBytesTheObjectHas(t *testing.T) {
	object := &fakeObject{content: []byte("one\ntwo\n")}
	backend := &TestBackend{GetBlobFunc: object.get}
	fuseFS, inode := newFSWithUploadedFile(t, backend, object.content)
	fuseFS.flags.ReadMergeKB = 0

	inode.mu.Lock()
	inode.Attributes.Size = 12
	inode.loadFromServer([]Range{{Start: 8, End: 12}}, 0, true)
	_, loading, _ := inode.buffers.GetHoles(8, 4)
	inode.loadFromServer([]Range{{Start: 0, End: 4}, {Start: 8, End: 12}}, 0, true)
	inode.mu.Unlock()
	if loading {
		t.Fatal("bytes past the end of the object were marked as loading")
	}

	deadline := time.Now().Add(time.Second)
	for {
		_, gets := object.seen()
		if len(gets) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("bytes 0-4 were not requested")
		}
		time.Sleep(time.Millisecond)
	}
	waitForNoRangeLocks(t, inode)
	if _, _, err := inode.sendRead(backend, "notes.txt", 8, 0, nil); err != nil {
		t.Fatalf("read of no bytes = %v", err)
	}
	if _, gets := object.seen(); len(gets) != 1 || gets[0].Start != 0 || gets[0].Count != 4 {
		t.Fatalf("reads = %+v, want one read of bytes 0-4", gets)
	}
}

// A flush that cannot read the rest of the file waits for the retry interval,
// as one whose upload failed does. It used to be started again at once.
func TestFlushWaitsToRetryWhenRestOfFileCannotBeRead(t *testing.T) {
	object := &fakeObject{content: []byte("one\n")}
	var reads int32
	backend := &TestBackend{PutBlobFunc: object.put}
	backend.GetBlobFunc = func(param *GetBlobInput) (*GetBlobOutput, error) {
		atomic.AddInt32(&reads, 1)
		return nil, syscall.EACCES
	}
	_, inode := newFSWithUploadedFile(t, backend, object.content)

	inode.mu.Lock()
	inode.Attributes.Size = 8
	inode.buffers.Add(4, []byte("two\n"), BUF_DIRTY, true)
	inode.SetCacheState(ST_MODIFIED)
	inode.mu.Unlock()

	if !inode.TryFlush(MAX_FLUSH_PRIORITY) {
		t.Fatal("the flusher did not pick up the modified file")
	}
	waitForInodeFlushes(t, inode, 0)
	waitForNoRangeLocks(t, inode)

	inode.mu.Lock()
	flushErr, state, dirty := inode.flushError, inode.CacheState, inode.buffers.AnyUnclean()
	inode.mu.Unlock()
	if flushErr == nil {
		t.Fatal("the failed flush recorded no error, so the flusher starts it again at once")
	}
	if state != ST_MODIFIED || !dirty {
		t.Fatalf("state=%d dirty=%v after a failed read, want the append kept for the retry", state, dirty)
	}
	if inode.TryFlush(MAX_FLUSH_PRIORITY) {
		t.Fatal("the flush was started again before the retry interval")
	}
	if got := atomic.LoadInt32(&reads); got != 1 {
		t.Fatalf("reads = %d, want 1", got)
	}
	if uploads, _ := object.seen(); len(uploads) != 0 {
		t.Fatalf("uploads = %q, want none", uploads)
	}
}

func TestFlushPartWaitsToRetryWhenPartCannotBeRead(t *testing.T) {
	flags := cfg.DefaultFlags()
	flags.HashAttr = ""
	fs := newUnitFS(flags)
	backend := &TestBackend{}
	backend.GetBlobFunc = func(param *GetBlobInput) (*GetBlobOutput, error) {
		return nil, syscall.EACCES
	}
	root := newRootWithBackend(fs, backend)
	inode := NewInode(fs, root, "model.bin")
	inode.Id = 2
	inode.SetCacheState(ST_MODIFIED)
	_, partSize := fs.partRange(0)
	inode.Attributes.Size = partSize
	inode.knownSize = partSize
	inode.knownETag = "etag-v1"
	inode.mpu = &MultipartBlobCommitInput{
		Key:      PString("model.bin"),
		UploadId: PString("upload-id"),
		Parts:    make([]*string, 10000),
	}
	inode.buffers.Add(0, []byte("dirty"), BUF_DIRTY, false)

	inode.mu.Lock()
	inode.flushPart(0)
	flushErr, dirty := inode.flushError, inode.buffers.AnyUnclean()
	inode.mu.Unlock()

	if flushErr == nil {
		t.Fatal("the failed part recorded no error, so the flusher starts it again at once")
	}
	if !dirty || inode.mpu == nil {
		t.Fatal("the modified part was dropped after a failed read")
	}
}

// Every mount in a process shares one transport, and with it the host's
// local ports.
func TestHTTPTransportLimitsConnectionsPerHost(t *testing.T) {
	transport := cfg.GetHTTPTransport()
	if transport.MaxConnsPerHost <= 0 {
		t.Fatal("the shared transport opens any number of connections to one host")
	}
	if transport.MaxConnsPerHost > transport.MaxIdleConnsPerHost {
		t.Fatalf("up to %d connections per host but only %d kept idle: the rest are closed after one request, and each close holds a local port for a minute",
			transport.MaxConnsPerHost, transport.MaxIdleConnsPerHost)
	}
}
