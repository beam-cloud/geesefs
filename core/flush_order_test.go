package core

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"sync"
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
