//go:build !windows

package core

import (
	"bytes"
	"context"
	"io"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jacobsa/fuse/fuseops"
	"github.com/yandex-cloud/geesefs/core/cfg"
)

func TestFUSEReadRetriesCleanConditionalIdentityConflict(t *testing.T) {
	payload := []byte(`{"model_type":"qwen3"}`)
	staleSize := uint64(len(payload) - 7)
	const (
		staleETag = "etag-v1"
		freshETag = "etag-v2"
	)
	var headCalls atomic.Int32
	var getCalls atomic.Int32
	backend := &TestBackend{
		HeadBlobFunc: func(param *HeadBlobInput) (*HeadBlobOutput, error) {
			headCalls.Add(1)
			return &HeadBlobOutput{BlobItemOutput: BlobItemOutput{
				Key:      &param.Key,
				ETag:     PString(freshETag),
				Size:     uint64(len(payload)),
				Metadata: map[string]*string{},
			}}, nil
		},
		GetBlobFunc: func(param *GetBlobInput) (*GetBlobOutput, error) {
			getCalls.Add(1)
			if param.IfMatch == nil {
				t.Fatal("conditional read omitted If-Match")
			}
			if *param.IfMatch == staleETag {
				return nil, syscall.EBUSY
			}
			if *param.IfMatch != freshETag {
				t.Fatalf("conditional read used ETag %q", *param.IfMatch)
			}
			start := min(param.Start, uint64(len(payload)))
			end := min(param.Start+param.Count, uint64(len(payload)))
			return &GetBlobOutput{
				Body: io.NopCloser(bytes.NewReader(payload[start:end])),
				HeadBlobOutput: HeadBlobOutput{BlobItemOutput: BlobItemOutput{
					Key:      &param.Key,
					ETag:     PString(freshETag),
					Size:     uint64(len(payload)),
					Metadata: map[string]*string{},
				}},
			}, nil
		},
	}

	flags := cfg.DefaultFlags()
	fs := newUnitFS(flags)
	fs.inodes = make(map[fuseops.InodeID]*Inode)
	fs.fileHandles = make(map[fuseops.HandleID]*FileHandle)
	root := newRootWithBackend(fs, backend)
	fs.inodes[root.Id] = root

	inode := NewInode(fs, root, "config.json")
	inode.Id = 2
	inode.Attributes.Size = staleSize
	inode.knownSize = staleSize
	inode.knownETag = staleETag
	inode.hashMetadataChecked = true
	inode.SetCacheState(ST_CACHED)
	root.insertChild(inode)
	fs.inodes[inode.Id] = inode

	const handleID fuseops.HandleID = 7
	fs.fileHandles[handleID] = NewFileHandle(inode)
	var invalidated atomic.Bool
	fsint := NewGoofysFuse(fs)
	fs.NotifyCallback = func(notifications []interface{}) {
		for _, notification := range notifications {
			inval, ok := notification.(*fuseops.NotifyInvalInode)
			if ok && inval.Inode == inode.Id && inval.Offset == 0 && inval.Length == -1 {
				invalidated.Store(true)
			}
		}
	}
	op := &fuseops.ReadFileOp{
		Inode:  inode.Id,
		Handle: handleID,
		Offset: 0,
		Size:   int64(len(payload)),
	}
	if err := fsint.ReadFile(context.Background(), op); err != nil {
		t.Fatal(err)
	}
	if got := bytes.Join(op.Data, nil); !bytes.Equal(got, payload) {
		t.Fatalf("read data = %q, want %q", got, payload)
	}
	if op.BytesRead != len(payload) {
		t.Fatalf("bytes read = %d, want %d", op.BytesRead, len(payload))
	}
	if got := getCalls.Load(); got != 2 {
		t.Fatalf("origin reads = %d, want stale attempt plus retry", got)
	}
	if got := headCalls.Load(); got != 1 {
		t.Fatalf("metadata refreshes = %d, want 1", got)
	}
	if got := inode.GetAttributes().Size; got != uint64(len(payload)) {
		t.Fatalf("refreshed inode size = %d, want %d", got, len(payload))
	}
	if !invalidated.Load() {
		t.Fatal("kernel inode was not invalidated after the remote identity changed")
	}
}

// A peer replaced a warm file with an equal-length file. A successful lookup
// changes its hash but not its inode number or size. FOPEN_KEEP_CACHE would
// let the kernel bypass ReadFile and continue serving the previous bytes.
func TestFUSEReopenReplacedCachedFile(t *testing.T) {
	ctx := context.Background()
	flags := cfg.DefaultFlags()
	flags.ExternalCacheDirectIO = false
	flags.NoPreloadDir = true
	flags.MinFileSizeForHashKB = 0
	flags.ExternalCacheClient = &fakeContentCache{
		readContentInto: func(_ context.Context, hash string, offset int64, dst []byte, _ struct{ RoutingKey string }) (int64, error) {
			return int64(copy(dst, hash[offset:])), nil
		},
	}
	version := "v1"
	heads := 0
	backend := &TestBackend{
		capabilities: &Capabilities{DirBlob: true},
		HeadBlobFunc: func(param *HeadBlobInput) (*HeadBlobOutput, error) {
			heads++
			return &HeadBlobOutput{BlobItemOutput: BlobItemOutput{
				Key: &param.Key, ETag: PString("etag-" + version), Size: 2,
				Metadata: map[string]*string{flags.HashAttr: PString(version)},
			}}, nil
		},
	}
	fs := newUnitFS(flags)
	root := newRootWithBackend(fs, backend)
	fs.inodes = map[fuseops.InodeID]*Inode{root.Id: root}
	fs.nextInodeID = root.Id + 1
	fs.fileHandles = make(map[fuseops.HandleID]*FileHandle)
	mount := NewGoofysFuse(fs)
	lookup := func() *Inode {
		t.Helper()
		op := &fuseops.LookUpInodeOp{Parent: root.Id, Name: "weights"}
		if err := mount.LookUpInode(ctx, op); err != nil {
			t.Fatal(err)
		}
		inode := fs.inodes[op.Entry.Child]
		if want := inode.AttrTime.Add(2 * time.Second); op.Entry.EntryExpiration != want || op.Entry.AttributesExpiration != want {
			t.Fatalf("hashed entry expires at %v, want %v", op.Entry.EntryExpiration, want)
		}
		return inode
	}
	inode := lookup()
	opens := 0
	flags.EventCallback = func(event cfg.EventType, data map[string]interface{}) {
		if event != cfg.EventCacheRead || data["path"] != "weights" || data["hash"] != version || data["size"] != uint64(2) {
			t.Fatalf("unexpected read event: %s %v", event, data)
		}
		if !inode.mu.TryLock() {
			t.Fatal("read callback ran under the inode lock")
		}
		inode.mu.Unlock()
		opens++
	}
	open := func(keep bool) func() {
		t.Helper()
		op := &fuseops.OpenFileOp{Inode: inode.Id}
		if err := mount.OpenFile(ctx, op); err != nil {
			t.Fatal(err)
		}
		if op.KeepPageCache != keep || op.UseDirectIO {
			t.Fatalf("opening %s: KeepPageCache=%v, want %v, directIO=%v", version, op.KeepPageCache, keep, op.UseDirectIO)
		}
		read := &fuseops.ReadFileOp{Inode: inode.Id, Handle: op.Handle, Size: 2}
		if err := mount.ReadFile(ctx, read); err != nil {
			t.Fatal(err)
		}
		if read.Callback != nil {
			defer read.Callback()
		}
		if got := string(bytes.Join(read.Data, nil)); got != version {
			t.Fatalf("read %q, want %q", got, version)
		}
		return func() {
			if err := mount.ReleaseFileHandle(ctx, &fuseops.ReleaseFileHandleOp{Handle: op.Handle}); err != nil {
				t.Fatal(err)
			}
		}
	}

	open(true)()
	if lookup() != inode || heads != 1 {
		t.Fatalf("cold lookup + warm reopen used %d HEADs, want 1", heads)
	}
	expire := func() {
		inode.AttrTime = time.Now().Add(-3 * time.Second)
		if lookup() != inode {
			t.Fatal("lookup replaced the inode")
		}
	}
	// A cached directory listing must not extend the child's TTL.
	root.dir.Gaps = []*SlurpGap{{start: "a", end: "z", loadTime: time.Now()}}
	expire()
	closeOld := open(true)
	version = "v2"
	expire()
	closeOld()
	closeFirst := open(false)
	open(false)()
	closeFirst()
	open(true)()
	if opens != 5 {
		t.Fatalf("cache read events = %d, want 5 (one per clean hashed open)", opens)
	}
	if heads != 3 {
		t.Fatalf("HEADs = %d, want one per expired lookup plus the cold lookup", heads)
	}

	// A LIST can report a new ETag before a HEAD supplies the new hash.
	version = "v3"
	inode.hashMetadataChecked = true
	inode.SetFromBlobItem(&BlobItemOutput{ETag: PString("etag-v3"), Size: 2})
	if inode.cacheHashForLog() != "" || !NewFileHandle(inode).shouldRetrieveHash() {
		t.Fatal("LIST carried the previous object's hash across an ETag change")
	}
	open(false)()
	open(true)()
	if opens != 6 {
		t.Fatalf("read event was emitted for an unverified open: got %d events", opens)
	}
	if heads != 4 {
		t.Fatalf("missing metadata should be filled once, got %d total HEADs", heads)
	}
}
