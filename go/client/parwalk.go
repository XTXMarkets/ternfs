// Copyright 2025 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: Apache-2.0 WITH LLVM-exception

// When you want to traverse the filesystem, but you also want the
// filepath. We have some workers per shard, to try to parallelize
// the work nicely. However there is a work-stealing of sorts otherwise
// it's very easy to end in deadlocks.
package client

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sync"
	"sync/atomic"

	"github.com/XTXMarkets/ternfs/go/core/log"
	"github.com/XTXMarkets/ternfs/go/msgs"
)

// ErrSkipSubtree, when returned from a Parwalk callback, tells Parwalk not to
// descend into the current entry. Inspired by filepath.SkipDir. Returning it
// for a non-directory entry is harmless -- there's nothing to skip.
var ErrSkipSubtree = errors.New("parwalk: skip subtree")

type parwarlkReq struct {
	id   msgs.InodeId
	path string
}

// What the walk needs from Client to list directories.
type parwalkClient interface {
	ShardRequest(log *log.Logger, shid msgs.ShardId, reqBody msgs.ShardRequest, respBody msgs.ShardResponse) error
	fullReadDir(log *log.Logger, dirId msgs.InodeId, flags msgs.FullReadDirFlags, startName string, startTime msgs.TernTime) (*msgs.FullReadDirResp, error)
}

type parwalkEnv struct {
	// Cancelled with the first error, which stops the walk.
	ctx                context.Context
	cancel             context.CancelCauseFunc
	wg                 sync.WaitGroup
	chans              []chan parwarlkReq
	client             parwalkClient
	snapshot           bool
	snapshotLatest     bool
	failOnReadDirError bool
	rootIds            map[msgs.InodeId]struct{}
	callback           func(ctx context.Context, parent msgs.InodeId, parentPath string, name string, creationTime msgs.TernTime, id msgs.InodeId, current bool, owned bool) error
}

func (env *parwalkEnv) visit(
	log *log.Logger,
	homeShid msgs.ShardId,
	parent msgs.InodeId,
	parentPath string,
	name string,
	creationTime msgs.TernTime,
	id msgs.InodeId,
	current bool,
	owned bool,
) error {
	if err := env.ctx.Err(); err != nil {
		return err
	}
	cbErr := env.callback(env.ctx, parent, parentPath, name, creationTime, id, current, owned)
	if errors.Is(cbErr, ErrSkipSubtree) {
		return nil
	}
	if cbErr != nil {
		return cbErr
	}
	// if it's not a directory, skip
	if id.Type() != msgs.DIRECTORY {
		return nil
	}
	// if it's not owned, skip
	if !owned && !env.snapshot {
		return nil
	}
	fullPath := path.Join(parentPath, name)
	if parent != msgs.NULL_INODE_ID && homeShid == id.Shard() {
		// same shard, handle right now
		return env.process(log, homeShid, id, fullPath)
	}
	req := parwarlkReq{
		id:   id,
		path: fullPath,
	}
	// count the request before a worker can finish it
	env.wg.Add(1)
	select {
	// pass to other shard
	case env.chans[id.Shard()] <- req:
		return nil
	// queue is full, do it yourself
	default:
		defer env.wg.Done()
		return env.process(log, homeShid, id, fullPath)
	}
}

// readDirError decides whether a failed directory read stops the walk. A
// directory deleted during the walk is skipped, unless it is a root.
func (env *parwalkEnv) readDirError(log *log.Logger, id msgs.InodeId, pathStr string, err error) error {
	if errors.Is(err, msgs.DIRECTORY_NOT_FOUND) || errors.Is(err, msgs.FILE_NOT_FOUND) {
		if _, root := env.rootIds[id]; !root {
			return nil
		}
	} else {
		log.Debug("failed to read dir %v at path %q: %v", id, pathStr, err)
		if !env.failOnReadDirError {
			return nil
		}
	}
	return fmt.Errorf("read dir %v at path %q: %w", id, pathStr, err)
}

func (env *parwalkEnv) process(
	log *log.Logger,
	homeShid msgs.ShardId,
	id msgs.InodeId,
	pathStr string,
) error {
	if env.snapshotLatest {
		return env.processSnapshotLatest(log, homeShid, id, pathStr)
	}
	if env.snapshot {
		cursor := msgs.FullReadDirCursor{}
		for {
			if err := env.ctx.Err(); err != nil {
				return err
			}
			flags := msgs.FullReadDirFlags(0)
			if cursor.Current {
				flags = msgs.FULL_READ_DIR_CURRENT
			}
			resp, err := env.client.fullReadDir(
				log,
				id,
				flags,
				cursor.StartName,
				cursor.StartTime,
			)
			if err != nil {
				return env.readDirError(log, id, pathStr, err)
			}
			for _, e := range resp.Results {
				if e.TargetId.Id() == msgs.NULL_INODE_ID { // no point looking at deletion edges
					continue
				}
				if err := env.visit(log, homeShid, id, pathStr, e.Name, e.CreationTime, e.TargetId.Id(), e.Current, e.Current || e.TargetId.Extra()); err != nil {
					return err
				}
			}
			if resp.Next.StartName == "" {
				break
			}
			cursor = resp.Next
		}
	} else {
		readReq := &msgs.ReadDirReq{
			DirId: id,
		}
		readResp := &msgs.ReadDirResp{}
		for {
			if err := env.ctx.Err(); err != nil {
				return err
			}
			if err := env.client.ShardRequest(log, id.Shard(), readReq, readResp); err != nil {
				return env.readDirError(log, id, pathStr, err)
			}
			for _, e := range readResp.Results {
				if err := env.visit(log, homeShid, id, pathStr, e.Name, e.CreationTime, e.TargetId, true, true); err != nil {
					return err
				}
			}
			if readResp.NextHash == 0 {
				break
			}
			readReq.StartHash = readResp.NextHash
		}
	}
	return nil
}

// processSnapshotLatest reads all snapshot edges of a directory newest-first
// and keeps, per name, the newest edge whose target is not NULL.
func (env *parwalkEnv) processSnapshotLatest(
	log *log.Logger,
	homeShid msgs.ShardId,
	id msgs.InodeId,
	pathStr string,
) error {
	type latestEdge struct {
		targetId     msgs.InodeId
		creationTime msgs.TernTime
		current      bool
		owned        bool
	}
	latest := map[string]latestEdge{}
	cursor := msgs.FullReadDirCursor{}
	for {
		if err := env.ctx.Err(); err != nil {
			return err
		}
		flags := msgs.FULL_READ_DIR_BACKWARDS
		if cursor.Current {
			flags |= msgs.FULL_READ_DIR_CURRENT
		}
		resp, err := env.client.fullReadDir(
			log,
			id,
			flags,
			cursor.StartName,
			cursor.StartTime,
		)
		if err != nil {
			return env.readDirError(log, id, pathStr, err)
		}
		for _, e := range resp.Results {
			if e.TargetId.Id() == msgs.NULL_INODE_ID {
				continue
			}
			if _, seen := latest[e.Name]; seen {
				continue
			}
			latest[e.Name] = latestEdge{
				targetId:     e.TargetId.Id(),
				creationTime: e.CreationTime,
				current:      e.Current,
				owned:        e.Current || e.TargetId.Extra(),
			}
		}
		if resp.Next.StartName == "" {
			break
		}
		cursor = resp.Next
	}
	for name, e := range latest {
		if err := env.visit(log, homeShid, id, pathStr, name, e.creationTime, e.targetId, e.current, e.owned); err != nil {
			return err
		}
	}
	return nil
}

type ParwalkOptions struct {
	WorkersPerShard int
	// FailOnReadDirError stops on read failures below the roots; missing roots always fail.
	FailOnReadDirError bool
	Snapshot           bool
	// SnapshotLatest, when true, iterates snapshot edges backwards (newest
	// first) and invokes the callback only for the newest non-null edge per
	// name. NULL (deletion) edges are ignored. Implies Snapshot=true. Useful
	// for walking a deleted/historical subtree.
	SnapshotLatest bool
	// QueueSize is how many directories can wait for each shard's workers,
	// zero meaning 10,000. When a shard's queue is full the worker that
	// found the directory reads it itself. All 256 queues are allocated
	// up front, 24 bytes per directory, so the default costs 61 MB per
	// walk.
	QueueSize int
}

// Parwalk traverses the subtree rooted at `root` (a path), invoking callback
// for each edge it visits. See ParwalkFromInode for a variant that starts
// from an inode id (useful when the root has no live path, e.g. a deleted
// directory).
//
// Cancelling ctx stops the walk, which then returns ctx's cause. Shard
// requests already in flight are not interrupted.
//
// The callback runs concurrently on the walk's goroutines. If it returns an
// error other than ErrSkipSubtree the walk stops and returns the first such
// error. The callback's context is cancelled when the walk stops, including
// when it finishes: a callback that waits should watch it, and work that
// outlives the walk must not use it. The walk's goroutines have exited by
// the time it returns.
func Parwalk(
	ctx context.Context,
	log *log.Logger,
	client *Client,
	options *ParwalkOptions,
	root string,
	callback func(ctx context.Context, parent msgs.InodeId, parentPath string, name string, creationTime msgs.TernTime, id msgs.InodeId, current bool, owned bool) error,
) error {
	return ParwalkMany(ctx, log, client, options, []string{root}, callback)
}

// ParwalkFromInode is like Parwalk but takes an inode id as the root instead
// of a path. `rootPath` is a cookie passed through to the callback as the
// parentPath of the root's children; it is not resolved against the
// filesystem, so callers may pass any string meaningful to their callback
// (e.g. a destination path when walking a deleted subtree to reconstruct it
// somewhere else).
func ParwalkFromInode(
	ctx context.Context,
	log *log.Logger,
	client *Client,
	options *ParwalkOptions,
	rootId msgs.InodeId,
	rootPath string,
	callback func(ctx context.Context, parent msgs.InodeId, parentPath string, name string, creationTime msgs.TernTime, id msgs.InodeId, current bool, owned bool) error,
) error {
	parentPath, name := parwalkSplitRoot(rootPath)
	return parwalkRunWithSeeds(ctx, log, client, options, callback, []parwalkSeed{
		{parentId: msgs.NULL_INODE_ID, parentPath: parentPath, name: name, creationTime: 0, rootId: rootId},
	})
}

// ParwalkMany walks several roots through a single shared 256×WorkersPerShard
// goroutine pool. Roots are resolved up front (so a typo in any root fails
// fast), on as many goroutines as the walk has workers, and then seeded one
// after another into the same pool, so the workers servicing one shard
// process edges from every root concurrently rather than idling between
// roots.
//
// The callback contract is identical to Parwalk; callers that want to know
// which root an edge belongs to can derive it from the parentPath argument.
func ParwalkMany(
	ctx context.Context,
	log *log.Logger,
	client *Client,
	options *ParwalkOptions,
	roots []string,
	callback func(ctx context.Context, parent msgs.InodeId, parentPath string, name string, creationTime msgs.TernTime, id msgs.InodeId, current bool, owned bool) error,
) error {
	seeds, err := parwalkResolveRoots(ctx, log, client, roots, 256*options.WorkersPerShard)
	if err != nil {
		return err
	}
	return parwalkRunWithSeeds(ctx, log, client, options, callback, seeds)
}

// parwalkResolveRoots resolves roots on up to `workers` goroutines and returns
// their seeds in the order given. The first failure stops the resolution and
// is returned.
func parwalkResolveRoots(
	ctx context.Context,
	log *log.Logger,
	client parwalkClient,
	roots []string,
	workers int,
) ([]parwalkSeed, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	dirs := parwalkDirs{entries: map[string]*parwalkDir{}}
	seeds := make([]parwalkSeed, len(roots))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(workers, len(roots)) {
		wg.Go(func() {
			for {
				i := int(next.Add(1) - 1)
				if i >= len(roots) || context.Cause(ctx) != nil {
					return
				}
				seed, err := dirs.resolveRoot(log, client, roots[i])
				if err != nil {
					cancel(fmt.Errorf("resolve %q: %w", roots[i], err))
					return
				}
				seeds[i] = seed
			}
		})
	}
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	return seeds, nil
}

// parwalkDirs holds the directories above the roots, which roots usually
// share, so that each is looked up once however many roots it holds.
type parwalkDirs struct {
	mu      sync.Mutex
	entries map[string]*parwalkDir
}

type parwalkDir struct {
	once sync.Once
	id   msgs.InodeId
	err  error
}

func (dirs *parwalkDirs) resolveRoot(log *log.Logger, client parwalkClient, root string) (parwalkSeed, error) {
	if !path.IsAbs(root) {
		return parwalkSeed{}, fmt.Errorf("expected absolute path, got '%v'", root)
	}
	parentPath, name := parwalkSplitRoot(root)
	if path.Clean(root) == "/" {
		return parwalkSeed{parentId: msgs.NULL_INODE_ID, parentPath: parentPath, name: name, rootId: msgs.ROOT_DIR_INODE_ID}, nil
	}
	parentId, err := dirs.dir(log, client, parentPath)
	if err != nil {
		return parwalkSeed{}, err
	}
	resp := msgs.LookupResp{}
	if err := client.ShardRequest(log, parentId.Shard(), &msgs.LookupReq{DirId: parentId, Name: name}, &resp); err != nil {
		return parwalkSeed{}, err
	}
	return parwalkSeed{
		parentId:     parentId,
		parentPath:   parentPath,
		name:         name,
		creationTime: resp.CreationTime,
		rootId:       resp.TargetId,
	}, nil
}

// dir resolves a clean absolute directory path, sharing the lookup with any
// other root under the same directory.
func (dirs *parwalkDirs) dir(log *log.Logger, client parwalkClient, dirPath string) (msgs.InodeId, error) {
	if dirPath == "/" {
		return msgs.ROOT_DIR_INODE_ID, nil
	}
	dirs.mu.Lock()
	d, ok := dirs.entries[dirPath]
	if !ok {
		d = &parwalkDir{}
		dirs.entries[dirPath] = d
	}
	dirs.mu.Unlock()
	d.once.Do(func() {
		parent, err := dirs.dir(log, client, path.Dir(dirPath))
		if err != nil {
			d.err = err
			return
		}
		resp := msgs.LookupResp{}
		if err := client.ShardRequest(log, parent.Shard(), &msgs.LookupReq{DirId: parent, Name: path.Base(dirPath)}, &resp); err != nil {
			d.err = err
			return
		}
		d.id = resp.TargetId
	})
	return d.id, d.err
}

// The parent path and name a root's own edge is reported with. The root is
// cleaned first: path.Dir and path.Base disagree about a trailing slash, so
// "/a/" would be reported as "/a/a".
func parwalkSplitRoot(root string) (parentPath string, name string) {
	root = path.Clean(root)
	return path.Dir(root), path.Base(root)
}

type parwalkSeed struct {
	parentId     msgs.InodeId
	parentPath   string
	name         string
	creationTime msgs.TernTime
	rootId       msgs.InodeId
}

func parwalkRunWithSeeds(
	ctx context.Context,
	log *log.Logger,
	client parwalkClient,
	options *ParwalkOptions,
	callback func(ctx context.Context, parent msgs.InodeId, parentPath string, name string, creationTime msgs.TernTime, id msgs.InodeId, current bool, owned bool) error,
	seeds []parwalkSeed,
) error {
	if options.WorkersPerShard < 1 {
		panic(fmt.Errorf("workersPerShard=%d < 1", options.WorkersPerShard))
	}
	if options.QueueSize < 0 {
		panic(fmt.Errorf("queueSize=%d < 0", options.QueueSize))
	}
	queueSize := options.QueueSize
	if queueSize == 0 {
		queueSize = 10_000
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	rootIds := make(map[msgs.InodeId]struct{}, len(seeds))
	for _, seed := range seeds {
		rootIds[seed.rootId] = struct{}{}
	}
	env := parwalkEnv{
		ctx:                ctx,
		cancel:             cancel,
		chans:              make([]chan parwarlkReq, 256),
		client:             client,
		callback:           callback,
		snapshot:           options.Snapshot || options.SnapshotLatest,
		snapshotLatest:     options.SnapshotLatest,
		failOnReadDirError: options.FailOnReadDirError,
		rootIds:            rootIds,
	}
	for i := 0; i < 256; i++ {
		env.chans[i] = make(chan parwarlkReq, queueSize)
	}
	var workers sync.WaitGroup
	for i := 0; i < 256; i++ {
		shid := msgs.ShardId(i)
		ch := env.chans[shid]
		for j := 0; j < options.WorkersPerShard; j++ {
			workers.Go(func() {
				for req := range ch {
					if err := env.process(log, shid, req.id, req.path); err != nil {
						env.cancel(err)
					}
					env.wg.Done()
				}
			})
		}
	}
	for _, s := range seeds {
		if err := env.visit(log, 0, s.parentId, s.parentPath, s.name, s.creationTime, s.rootId, true, true); err != nil {
			env.cancel(err)
			break
		}
	}
	// Once every request is done nothing can send any more, so the queues
	// can be closed to stop the workers.
	env.wg.Wait()
	for _, ch := range env.chans {
		close(ch)
	}
	workers.Wait()
	return context.Cause(ctx)
}
