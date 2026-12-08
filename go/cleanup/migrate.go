// Copyright 2025 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package cleanup

import (
	"bytes"
	"container/heap"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/XTXMarkets/ternfs/go/cleanup/scratch"
	"github.com/XTXMarkets/ternfs/go/client"
	"github.com/XTXMarkets/ternfs/go/core/bufpool"
	"github.com/XTXMarkets/ternfs/go/core/log"
	"github.com/XTXMarkets/ternfs/go/core/parity"
	"github.com/XTXMarkets/ternfs/go/core/rs"
	"github.com/XTXMarkets/ternfs/go/core/timing"
	"github.com/XTXMarkets/ternfs/go/msgs"
)

type MigrateStats struct {
	MigratedFiles  uint64
	MigratedBlocks uint64
	MigratedBytes  uint64
	FilesToMigrate uint64
	SkippedSpans   uint64
}

type MigrateState struct {
	Stats MigrateStats
}

func fetchBlock(
	log *log.Logger,
	c *client.Client,
	bufPool *bufpool.BufPool,
	fileId msgs.InodeId,
	blockServices []msgs.BlockService,
	blockSize uint32,
	block *msgs.FetchedBlock,
) (*bufpool.Buf, error) {
	blockService := &blockServices[block.BlockServiceIx]
	// fail immediately to other block services
	var crc client.CrcAccumulator
	var br client.BlockReader
	br.New(bufPool, 0, blockSize, &crc)
	defer func() {
		bufPool.Put(br.AcquireBuf())
	}()
	if err := c.FetchBlock(log, &timing.NoTimeouts, blockService, block.BlockId, 0, blockSize, &br); err != nil {
		log.Info("couldn't fetch block %v in file %v in block service %v: %v", block.BlockId, fileId, blockService, err)
		return nil, err
	}
	if block.Crc != crc.Crc {
		panic(fmt.Errorf("read %v CRC instead of %v", crc.Crc, block.Crc))
	}
	return br.AcquireBuf(), nil
}

func writeBlock(
	log *log.Logger,
	c *client.Client,
	scratch scratch.ScratchFile,
	file msgs.InodeId,
	blacklist []msgs.BlacklistEntry,
	blockSize uint32,
	storageClass msgs.StorageClass,
	location msgs.Location,
	block *msgs.FetchedBlock,
	newContents io.ReadSeeker,
) (msgs.InodeId, msgs.BlockId, msgs.BlockServiceId, uint64, error) {
	lockedScratchFile, err := scratch.Lock()
	if err != nil {
		return msgs.NULL_INODE_ID, 0, 0, 0, err
	}
	defer lockedScratchFile.Unlock()

	initiateSpanReq := msgs.AddSpanAtLocationInitiateReq{
		LocationId: location,
		Req: msgs.AddSpanInitiateWithReferenceReq{
			Req: msgs.AddSpanInitiateReq{
				FileId:       lockedScratchFile.FileId(),
				Cookie:       lockedScratchFile.Cookie(),
				ByteOffset:   lockedScratchFile.Size(),
				Size:         blockSize,
				Crc:          block.Crc,
				StorageClass: storageClass,
				Blacklist:    blacklist[:],
				Parity:       parity.MkParity(1, 0),
				Stripes:      1,
				CellSize:     blockSize,
				Crcs:         []msgs.Crc{block.Crc},
			},
			Reference: file,
		},
	}

	initiateSpanResp := msgs.AddSpanAtLocationInitiateResp{}
	if err := c.ShardRequest(log, lockedScratchFile.Shard(), &initiateSpanReq, &initiateSpanResp); err != nil {
		lockedScratchFile.ClearOnUnlock(fmt.Sprintf("failed to initiate span at %v for file %v: %v", lockedScratchFile.Size(), file, err))
		return msgs.NULL_INODE_ID, 0, 0, 0, err
	}
	dstBlock := &initiateSpanResp.Resp.Blocks[0]
	var writeProof [8]byte
	writeProof, err = c.WriteBlock(log, nil, dstBlock, newContents, blockSize, block.Crc)
	certifySpanResp := msgs.AddSpanCertifyResp{}
	if err != nil {
		lockedScratchFile.ClearOnUnlock(fmt.Sprintf("failed to write block %v at %v for file %v: %v", dstBlock.BlockId, lockedScratchFile.Size(), file, err))
		return msgs.NULL_INODE_ID, 0, 0, 0, err
	}
	err = c.ShardRequest(
		log,
		lockedScratchFile.Shard(),
		&msgs.AddSpanCertifyReq{
			FileId:     lockedScratchFile.FileId(),
			Cookie:     lockedScratchFile.Cookie(),
			ByteOffset: lockedScratchFile.Size(),
			Proofs:     []msgs.BlockProof{{BlockId: dstBlock.BlockId, Proof: writeProof}},
		},
		&certifySpanResp,
	)
	offset := lockedScratchFile.Size()
	lockedScratchFile.AddSize(uint64(blockSize))
	if err != nil {
		lockedScratchFile.ClearOnUnlock(fmt.Sprintf("failed to certify span at %v for file %v: %v", offset, file, err))
		return msgs.NULL_INODE_ID, 0, 0, 0, err
	}
	return lockedScratchFile.FileId(), dstBlock.BlockId, dstBlock.BlockServiceId, offset, nil
}

var errBlockUnrecoverable = errors.New("block cannot be read or reconstructed in this location")

type recoveredBlock struct {
	scratchFileId msgs.InodeId
	scratchOffset uint64
	newBlockId    msgs.BlockId
	newBlockSvcId msgs.BlockServiceId
}

func obtainBlockData(
	log *log.Logger,
	c *client.Client,
	bufPool *bufpool.BufPool,
	fileId msgs.InodeId,
	blockServices []msgs.BlockService,
	body *msgs.FetchedBlockServices,
	blockIx uint8,
	usable func(ix int) bool,
) (*bufpool.Buf, error) {
	blockSize := body.CellSize * uint32(body.Stripes)
	blocks := body.Blocks
	D := body.Parity.DataBlocks()

	// 1. direct read of the wanted block
	if usable(int(blockIx)) {
		if data, err := fetchBlock(log, c, bufPool, fileId, blockServices, blockSize, &blocks[blockIx]); err == nil {
			return data, nil
		} else {
			log.Debug("could not read block %v directly: %v, will try to reconstruct", blocks[blockIx].BlockId, err)
		}
	}

	// 2a. mirror: any other good copy is the same bytes
	if D == 1 {
		for otherIx := range blocks {
			if uint8(otherIx) == blockIx || !usable(otherIx) {
				continue
			}
			if data, err := fetchBlock(log, c, bufPool, fileId, blockServices, blockSize, &blocks[otherIx]); err == nil {
				return data, nil
			}
		}
		return nil, errBlockUnrecoverable
	}

	// 2b. RS reconstruct from D good blocks other than the wanted one
	haveBlocks := [][]byte{}
	var haveBlocksIxs uint32
	for otherIx := range blocks {
		if uint8(otherIx) == blockIx || !usable(otherIx) {
			continue
		}
		data, err := fetchBlock(log, c, bufPool, fileId, blockServices, blockSize, &blocks[otherIx])
		if err != nil {
			log.Info("could not fetch block %v: %v, might try other ones", blocks[otherIx].BlockId, err)
			continue
		}
		defer bufPool.Put(data)
		haveBlocks = append(haveBlocks, data.Bytes())
		haveBlocksIxs |= uint32(1) << otherIx
		if len(haveBlocks) >= D {
			break
		}
	}
	if len(haveBlocks) < D {
		return nil, errBlockUnrecoverable
	}
	out := bufPool.Get(int(blockSize))
	rs.Get(body.Parity).RecoverInto(haveBlocksIxs, haveBlocks, blockIx, out.Bytes())
	return out, nil
}

func recoverBlock(
	log *log.Logger,
	c *client.Client,
	bufPool *bufpool.BufPool,
	fileId msgs.InodeId,
	scratchFile scratch.ScratchFile,
	blockServices []msgs.BlockService,
	blacklist []msgs.BlacklistEntry,
	locations []msgs.FetchedBlockServices,
	usableByLoc [][]bool, // usableByLoc[loc][block]: safe to use as a source
	dstLocIx int,
	blockIx uint8,
) (recoveredBlock, error) {
	dstBody := &locations[dstLocIx]
	// Own location first (cheapest — no inter-region traffic), then the rest.
	order := append([]int{dstLocIx}, otherLocationIxs(len(locations), dstLocIx)...)
	for _, srcLocIx := range order {
		usable := func(ix int) bool { return usableByLoc[srcLocIx][ix] }
		data, err := obtainBlockData(log, c, bufPool, fileId, blockServices, &locations[srcLocIx], blockIx, usable)
		if err == errBlockUnrecoverable {
			continue
		}
		if err != nil {
			return recoveredBlock{}, err
		}
		blockSize := dstBody.CellSize * uint32(dstBody.Stripes)
		scratchFileId, newBlockId, newBlockSvcId, offset, werr := writeBlock(log, c, scratchFile, fileId, blacklist, blockSize, dstBody.StorageClass, dstBody.LocationId, &dstBody.Blocks[blockIx], bytes.NewReader(data.Bytes()))
		bufPool.Put(data)
		if werr != nil {
			return recoveredBlock{}, werr
		}
		if srcLocIx != dstLocIx {
			log.Debug("recovered block %v in file %v from location %v", dstBody.Blocks[blockIx].BlockId, fileId, locations[srcLocIx].LocationId)
		}
		return recoveredBlock{scratchFileId: scratchFileId, scratchOffset: offset, newBlockId: newBlockId, newBlockSvcId: newBlockSvcId}, nil
	}
	return recoveredBlock{}, errBlockUnrecoverable
}

func otherLocationIxs(n, skip int) []int {
	out := make([]int, 0, n-1)
	for i := 0; i < n; i++ {
		if i != skip {
			out = append(out, i)
		}
	}
	return out
}

type timeStats struct {
	startedAt       int64 // unix nanos
	lastReportAt    int64 // unix nanos
	lastReportBytes uint64
}

func newTimeStats() *timeStats {
	now := time.Now().UnixNano()
	return &timeStats{startedAt: now, lastReportAt: now}
}

func printStatsLastReport(log *log.Logger, what string, c *client.Client, stats *MigrateStats, timeStats *timeStats, progressReportAlert *log.XmonNCAlert, lastReport int64, now int64) {
	timeSinceLastReport := time.Duration(now - lastReport)
	timeSinceStart := time.Duration(now - atomic.LoadInt64(&timeStats.startedAt))
	overallMB := float64(stats.MigratedBytes) / 1e6
	overallMBs := 1000.0 * overallMB / float64(timeSinceStart.Milliseconds())
	recentMB := float64(stats.MigratedBytes-timeStats.lastReportBytes) / 1e6
	recentMBs := 1000.0 * recentMB / float64(timeSinceLastReport.Milliseconds())
	log.RaiseNC(progressReportAlert, "%s %0.2fMB in %v blocks in %v files, at %.2fMB/s (recent), %0.2fMB/s (overall), %v spans of transient files left for later", what, overallMB, stats.MigratedBlocks, stats.MigratedFiles, recentMBs, overallMBs, atomic.LoadUint64(&stats.SkippedSpans))
	timeStats.lastReportAt = now
	timeStats.lastReportBytes = stats.MigratedBytes
}

func printMigrateStats(log *log.Logger, what string, c *client.Client, stats *MigrateStats, timeStats *timeStats, progressReportAlert *log.XmonNCAlert) {
	printStatsLastReport(log, what, c, stats, timeStats, progressReportAlert, atomic.LoadInt64(&timeStats.lastReportAt), time.Now().UnixNano())
}

// We reuse this functionality for scrubbing, they're basically doing the same
// thing.
func migrateBlocksInFileGeneric(
	log *log.Logger,
	c *client.Client,
	bufPool *bufpool.BufPool,
	stats *MigrateStats,
	timeStats *timeStats,
	progressReportAlert *log.XmonNCAlert,
	what string,
	shouldMigrate func(blockService *msgs.BlockService, blockSize uint32, block *msgs.FetchedBlock) (bool, error),
	scratchFile scratch.ScratchFile,
	fileId msgs.InodeId,
) error {
	if timeStats != nil {
		defer func() {
			lastReportAt := atomic.LoadInt64(&timeStats.lastReportAt)
			now := time.Now().UnixNano()
			if (now - lastReportAt) > time.Minute.Nanoseconds() {
				if atomic.CompareAndSwapInt64(&timeStats.lastReportAt, lastReportAt, now) {
					printStatsLastReport(log, what, c, stats, timeStats, progressReportAlert, lastReportAt, now)
				}
			}
		}()
	}
	// do not migrate transient files -- they might have spans not fully written yet
	{
		err := c.ShardRequest(log, fileId.Shard(), &msgs.StatFileReq{Id: fileId}, &msgs.StatFileResp{})
		if err == msgs.FILE_NOT_FOUND {
			if err := c.ShardRequest(log, fileId.Shard(), &msgs.StatTransientFileReq{Id: fileId}, &msgs.StatTransientFileResp{}); err != nil {
				return nil
			}
			log.Debug("skipping transient file %v", fileId)
			return nil
		}
		if err != nil {
			return err
		}
	}
	fileSpansReq := msgs.FileSpansReq{
		FileId:     fileId,
		ByteOffset: 0,
	}
	fileSpansResp := msgs.FileSpansResp{}
	for {
		if err := c.ShardRequest(log, fileId.Shard(), &fileSpansReq, &fileSpansResp); err != nil {
			return err
		}
		for spanIx := range fileSpansResp.Spans {
			span := &fileSpansResp.Spans[spanIx]
			if span.Header.IsInline {
				continue
			}
			locationsBody := span.Body.(*msgs.FetchedLocations)

			toMigrate := make([][]bool, len(locationsBody.Locations))
			usableByLoc := make([][]bool, len(locationsBody.Locations))
			for lIx := range locationsBody.Locations {
				lb := &locationsBody.Locations[lIx]
				toMigrate[lIx] = make([]bool, len(lb.Blocks))
				usableByLoc[lIx] = make([]bool, len(lb.Blocks))
				for blockIx := range lb.Blocks {
					block := &lb.Blocks[blockIx]
					bs := &fileSpansResp.BlockServices[block.BlockServiceIx]
					selected, err := shouldMigrate(bs, lb.CellSize*uint32(lb.Stripes), block)
					if err != nil {
						return err
					}
					toMigrate[lIx][blockIx] = selected
					usableByLoc[lIx][blockIx] = !selected && bs.Flags.CanRead()
				}
			}
			for locIx := range locationsBody.Locations {
				body := &locationsBody.Locations[locIx]

				blocksToMigrateIxs := []uint8{} // indices
				for blockIx := range body.Blocks {
					if toMigrate[locIx][blockIx] {
						blocksToMigrateIxs = append(blocksToMigrateIxs, uint8(blockIx))
					}
				}
				if len(blocksToMigrateIxs) == 0 {
					continue
				}
				D := body.Parity.DataBlocks()
				P := body.Parity.ParityBlocks()
				B := body.Parity.Blocks()
				// we keep going until we're out of bad blocks. in the overwhelming majority
				// of cases it'll only be once.
				blacklist := make([]msgs.BlacklistEntry, B)
				for blockIx, block := range body.Blocks {
					failureDomain, ok := c.GetFailureDomainForBlockService(fileSpansResp.BlockServices[block.BlockServiceIx].Id)
					if !ok {
						return fmt.Errorf("could not find failure domain for [%v]", fileSpansResp.BlockServices[block.BlockServiceIx].Id)
					}

					blacklist[blockIx].BlockService = fileSpansResp.BlockServices[block.BlockServiceIx].Id
					blacklist[blockIx].FailureDomain = failureDomain
				}
				for _, blockToMigrateIx := range blocksToMigrateIxs {
					blockToMigrateId := body.Blocks[blockToMigrateIx].BlockId
					log.Debug("will migrate block %v in file %v", blockToMigrateId, fileId)
					// Obtain the block from the cheapest available source: this
					// location (direct read, then local reconstruct), then any
					// other location (remote read, then remote reconstruct).
					rb, err := recoverBlock(log, c, bufPool, fileId, scratchFile, fileSpansResp.BlockServices, blacklist, locationsBody.Locations, usableByLoc, locIx, blockToMigrateIx)
					if err == errBlockUnrecoverable {
						if _, statErr := c.StatFile(log, fileId); statErr == msgs.FILE_NOT_FOUND || statErr == msgs.FILE_IS_TRANSIENT {
							log.Debug("not alerting about unrecoverable block %v because file %v is %v", blockToMigrateId, fileId, statErr)
							return nil
						} else if statErr != nil {
							return statErr
						}
						// No location can produce this block: genuine data-loss risk.
						// Don't fail the run (retrying won't help until blocks come
						// back); alert and move on.
						log.RaiseAlert("could not recover block %v in file %v from any location (P=%d, D=%d)", blockToMigrateId, fileId, P, D)
						return nil
					}
					if err != nil {
						return err
					}
					failureDomain, ok := c.GetFailureDomainForBlockService(rb.newBlockSvcId)
					if !ok {
						return fmt.Errorf("could not find failure domain for [%v]", rb.newBlockSvcId)
					}
					blacklist = append(blacklist, msgs.BlacklistEntry{FailureDomain: failureDomain, BlockService: rb.newBlockSvcId})
					if rb.newBlockId != 0 {
						swapReq := msgs.SwapBlocksReq{
							FileId1:     fileId,
							ByteOffset1: span.Header.ByteOffset,
							BlockId1:    blockToMigrateId,
							FileId2:     rb.scratchFileId,
							ByteOffset2: rb.scratchOffset,
							BlockId2:    rb.newBlockId,
						}
						if err := c.ShardRequest(log, fileId.Shard(), &swapReq, &msgs.SwapBlocksResp{}); err != nil {
							return err
						}
						atomic.AddUint64(&stats.MigratedBlocks, 1)
						atomic.AddUint64(&stats.MigratedBytes, uint64(D*int(body.CellSize)))
					}
				}
			}
		}
		if fileSpansResp.NextOffset == 0 {
			break
		}
		fileSpansReq.ByteOffset = fileSpansResp.NextOffset
	}
	atomic.AddUint64(&stats.MigratedFiles, 1)
	log.Debug("finished migrating file %v, %v files migrated so far", fileId, stats.MigratedFiles)
	return nil
}

// A batch of REPLACE_BLOCKS items, all in one scratch file
type replaceBatch struct {
	scratchId msgs.InodeId
	items     []msgs.ReplaceBlock
	sizes     []uint32
	// files with blocks that were rebuilt but not replaced
	unreplaced []msgs.InodeId
}

// Rebuilds the files' blocks that are on decommissioned block services in
// the location into the scratch file, and swaps them into the files with
// REPLACE_BLOCKS, many at a time. The files must be in the scratch file's
// shard. Returns an error per file.
//
// One block the shard won't take fails its whole batch. The files in a failed
// batch are tried again straight away, each on its own, so that the others
// don't wait with it. A block that still isn't replaced waits for the next
// scan of its block service.
func replaceDecommissionedBlocks(
	log *log.Logger,
	c *client.Client,
	bufPool *bufpool.BufPool,
	stats *MigrateStats,
	scratchFile scratch.ScratchFile,
	files []msgs.InodeId,
	location msgs.Location,
	shouldMigrate func(*msgs.BlockService, uint32, *msgs.FetchedBlock) (bool, error),
) []error {
	batch := replaceBatch{}
	errs := make([]error, len(files))
	fileIx := make(map[msgs.InodeId]int, len(files))
	for i, fileId := range files {
		fileIx[fileId] = i
		errs[i] = rebuildDecommissionedBlocks(log, c, bufPool, stats, scratchFile, &batch, fileId, location, shouldMigrate)
	}
	batch.flush(log, c, stats, scratchFile)
	retried := map[msgs.InodeId]bool{}
	for _, fileId := range batch.unreplaced {
		if retried[fileId] {
			continue
		}
		retried[fileId] = true
		single := replaceBatch{}
		err := rebuildDecommissionedBlocks(log, c, bufPool, stats, scratchFile, &single, fileId, location, shouldMigrate)
		single.flush(log, c, stats, scratchFile)
		if i := fileIx[fileId]; errs[i] == nil {
			errs[i] = err
		}
	}
	for i := range files {
		if errs[i] == nil {
			atomic.AddUint64(&stats.MigratedFiles, 1)
		} else if errs[i] == msgs.FILE_NOT_FOUND {
			errs[i] = nil
		}
	}
	return errs
}

func rebuildDecommissionedBlocks(
	log *log.Logger,
	c *client.Client,
	bufPool *bufpool.BufPool,
	stats *MigrateStats,
	scratchFile scratch.ScratchFile,
	batch *replaceBatch,
	fileId msgs.InodeId,
	location msgs.Location,
	shouldMigrate func(*msgs.BlockService, uint32, *msgs.FetchedBlock) (bool, error),
) error {
	req := msgs.FileSpansReq{FileId: fileId}
	for {
		resp := msgs.FileSpansResp{}
		if err := c.ShardRequest(log, fileId.Shard(), &req, &resp); err != nil {
			return err
		}
		for spanIx, span := range resp.Spans {
			if span.Header.IsInline {
				continue
			}
			checkDeadline := resp.NextOffset == 0 && spanIx == len(resp.Spans)-1
			locations := span.Body.(*msgs.FetchedLocations).Locations
			for locIx := range locations {
				blocks := &locations[locIx]
				if blocks.LocationId != location {
					continue
				}
				var blacklist []msgs.BlacklistEntry
				for blockIx := range blocks.Blocks {
					block := &blocks.Blocks[blockIx]
					bs := &resp.BlockServices[block.BlockServiceIx]
					if !bs.Flags.HasAny(msgs.TERNFS_BLOCK_SERVICE_DECOMMISSIONED) {
						continue
					}
					selected, err := shouldMigrate(bs, blocks.CellSize*uint32(blocks.Stripes), block)
					if err != nil {
						return err
					}
					if !selected {
						continue
					}
					if checkDeadline {
						checkDeadline = false
						if transientBeforeDeadline(log, c, fileId) {
							log.Debug("not replacing blocks in the last span of transient file %v before its deadline", fileId)
							atomic.AddUint64(&stats.SkippedSpans, 1)
							// This is the final span of the final page.
							return nil
						}
					}
					if blacklist == nil {
						for _, sibling := range blocks.Blocks {
							id := resp.BlockServices[sibling.BlockServiceIx].Id
							failureDomain, ok := c.GetFailureDomainForBlockService(id)
							if !ok {
								return fmt.Errorf("could not find failure domain for [%v]", id)
							}
							blacklist = append(blacklist, msgs.BlacklistEntry{FailureDomain: failureDomain, BlockService: id})
						}
					}
					item, err := rebuildBlock(log, c, bufPool, scratchFile, fileId, span.Header.ByteOffset, resp.BlockServices, blacklist, locations, locIx, uint8(blockIx))
					if err == errBlockUnrecoverable {
						// Only a live file's data is at risk, deleted files are GC's business.
						// Either way, try again at the next scan of the block service.
						if _, statErr := c.StatFile(log, fileId); statErr == msgs.FILE_NOT_FOUND || statErr == msgs.FILE_IS_TRANSIENT {
							log.Debug("not alerting about unrecoverable block %v because file %v is %v", block.BlockId, fileId, statErr)
						} else if statErr != nil {
							log.Info("could not replace block %v in file %v: %v, and could not stat the file: %v", block.BlockId, fileId, err, statErr)
						} else {
							log.RaiseAlert("could not recover block %v in file %v from any location (P=%d, D=%d)", block.BlockId, fileId, blocks.Parity.ParityBlocks(), blocks.Parity.DataBlocks())
						}
						continue
					}
					if err != nil {
						log.Info("could not rebuild block %v in file %v: %v", block.BlockId, fileId, err)
						continue
					}
					batch.add(log, c, stats, scratchFile, item.scratchId, item.req, blocks.CellSize*uint32(blocks.Stripes))
					failureDomain, ok := c.GetFailureDomainForBlockService(item.newBlockService)
					if !ok {
						return fmt.Errorf("could not find failure domain for [%v]", item.newBlockService)
					}
					blacklist = append(blacklist, msgs.BlacklistEntry{FailureDomain: failureDomain, BlockService: item.newBlockService})
				}
			}
		}
		if resp.NextOffset == 0 {
			return nil
		}
		req.ByteOffset = resp.NextOffset
	}
}

// Whether the file is transient and before its deadline. REPLACE_BLOCKS then
// refuses its last span if the span is dirty, which fails the whole request
// in apply. We can't see the span's state, so a clean last span of a file
// still being written is left for a later scan too.
func transientBeforeDeadline(log *log.Logger, c *client.Client, fileId msgs.InodeId) bool {
	// A lookup by id, which doesn't find the linked files that are most of
	// what we see.
	if err := c.ShardRequest(log, fileId.Shard(), &msgs.StatTransientFileReq{Id: fileId}, &msgs.StatTransientFileResp{}); err != nil {
		// linked, gone, or we can't tell: try the span as before
		return false
	}
	visit := msgs.VisitTransientFilesResp{}
	if err := c.ShardRequest(log, fileId.Shard(), &msgs.VisitTransientFilesReq{BeginId: fileId}, &visit); err != nil {
		return false
	}
	return len(visit.Files) > 0 && visit.Files[0].Id == fileId && msgs.Now() <= visit.Files[0].DeadlineTime
}

// Locations only have to agree on the span's size and CRC. Block i of another
// location holds the same bytes as ours only if it splits the span the same way.
func sameBlockLayout(a, b *msgs.FetchedBlockServices) bool {
	return a.Parity == b.Parity && a.Stripes == b.Stripes && a.CellSize == b.CellSize && len(a.Blocks) == len(b.Blocks)
}

type rebuiltBlock struct {
	scratchId       msgs.InodeId
	newBlockService msgs.BlockServiceId
	req             msgs.ReplaceBlock
}

func rebuildBlock(
	log *log.Logger,
	c *client.Client,
	bufPool *bufpool.BufPool,
	scratchFile scratch.ScratchFile,
	fileId msgs.InodeId,
	byteOffset uint64,
	blockServices []msgs.BlockService,
	blacklist []msgs.BlacklistEntry,
	locations []msgs.FetchedBlockServices,
	dstLocIx int,
	blockIx uint8,
) (rebuiltBlock, error) {
	dst := &locations[dstLocIx]
	oldBlock := &dst.Blocks[blockIx]
	for _, srcLocIx := range append([]int{dstLocIx}, otherLocationIxs(len(locations), dstLocIx)...) {
		src := &locations[srcLocIx]
		if srcLocIx != dstLocIx && !sameBlockLayout(dst, src) {
			log.Debug("not recovering block %v in file %v from location %v, it splits the span differently", oldBlock.BlockId, fileId, src.LocationId)
			continue
		}
		usable := func(ix int) bool {
			return !(srcLocIx == dstLocIx && ix == int(blockIx)) && blockServices[src.Blocks[ix].BlockServiceIx].Flags.CanRead()
		}
		data, err := obtainBlockData(log, c, bufPool, fileId, blockServices, src, blockIx, usable)
		if err == errBlockUnrecoverable {
			continue
		}
		if err != nil {
			return rebuiltBlock{}, err
		}
		blockSize := dst.CellSize * uint32(dst.Stripes)
		scratchId, newBlockId, newBlockService, scratchOffset, err := writeBlock(log, c, scratchFile, fileId, blacklist, blockSize, dst.StorageClass, dst.LocationId, oldBlock, bytes.NewReader(data.Bytes()))
		bufPool.Put(data)
		if err != nil {
			return rebuiltBlock{}, err
		}
		return rebuiltBlock{
			scratchId:       scratchId,
			newBlockService: newBlockService,
			req: msgs.ReplaceBlock{
				FileId:            fileId,
				ByteOffset:        byteOffset,
				OldBlockId:        oldBlock.BlockId,
				OldBlockServiceId: blockServices[oldBlock.BlockServiceIx].Id,
				ScratchByteOffset: scratchOffset,
				NewBlockId:        newBlockId,
			},
		}, nil
	}
	return rebuiltBlock{}, errBlockUnrecoverable
}

func (b *replaceBatch) add(log *log.Logger, c *client.Client, stats *MigrateStats, scratchFile scratch.ScratchFile, scratchId msgs.InodeId, item msgs.ReplaceBlock, blockSize uint32) {
	if scratchId != b.scratchId {
		// the scratch file was scrapped, after a failed write or at the end of its lifetime
		if len(b.items) > 0 {
			log.Info("scratch file %v is gone with %v blocks in it", b.scratchId, len(b.items))
		}
		b.giveUp()
		b.scratchId = scratchId
	}
	b.items = append(b.items, item)
	b.sizes = append(b.sizes, blockSize)
	if len(b.items) == msgs.MAX_REPLACE_BLOCKS {
		b.flush(log, c, stats, scratchFile)
	}
}

// file@offset of each item, for logging
func replaceItemsString(items []msgs.ReplaceBlock) string {
	s := make([]string, len(items))
	for i, item := range items {
		s[i] = fmt.Sprintf("%v@%v", item.FileId, item.ByteOffset)
	}
	return strings.Join(s, " ")
}

// The batch's blocks stay in a scratch file that has been or will be scrapped.
func (b *replaceBatch) giveUp() {
	for _, item := range b.items {
		b.unreplaced = append(b.unreplaced, item.FileId)
	}
	b.items = b.items[:0]
	b.sizes = b.sizes[:0]
}

// If the batch fails the scratch file is scrapped, so that the next batch
// starts from an empty one.
func (b *replaceBatch) flush(log *log.Logger, c *client.Client, stats *MigrateStats, scratchFile scratch.ScratchFile) {
	if len(b.items) == 0 {
		return
	}
	locked, err := scratchFile.Lock()
	if err != nil {
		log.Info("could not lock scratch file to replace %v blocks: %v", len(b.items), err)
		b.giveUp()
		return
	}
	defer locked.Unlock()
	if locked.FileId() != b.scratchId {
		log.Info("scratch file %v is gone with %v blocks in it", b.scratchId, len(b.items))
		b.giveUp()
		return
	}
	req := msgs.ReplaceBlocksReq{ScratchId: b.scratchId, ScratchCookie: locked.Cookie(), Blocks: b.items}
	if err := c.ShardRequest(log, locked.Shard(), &req, &msgs.ReplaceBlocksResp{}); err != nil {
		log.Info("could not replace %v blocks in scratch file %v: %v, items %s", len(b.items), b.scratchId, err, replaceItemsString(b.items))
		locked.ClearOnUnlock(fmt.Sprintf("%v blocks were not replaced", len(b.items)))
		b.giveUp()
		return
	}
	for _, size := range b.sizes {
		atomic.AddUint64(&stats.MigratedBlocks, 1)
		atomic.AddUint64(&stats.MigratedBytes, uint64(size))
	}
	b.items = b.items[:0]
	b.sizes = b.sizes[:0]
	locked.ResetSize()
}

// Migrates the blocks in that block service, in that file.
//
// If the source block service it's still healthy, it'll just copy the block over, otherwise
// it'll be recovered from the other. If possible, anyway.
func MigrateBlocksInFile(
	log *log.Logger,
	c *client.Client,
	stats *MigrateStats,
	progressReportAlert *log.XmonNCAlert,
	blockServiceId msgs.BlockServiceId,
	fileId msgs.InodeId,
) error {
	scratchFile := scratch.NewScratchFile(log, c, fileId.Shard(), fmt.Sprintf("migrating file %v", fileId))
	defer scratchFile.Close()
	shouldMigrate := func(blockService *msgs.BlockService, blockSize uint32, block *msgs.FetchedBlock) (bool, error) {
		return blockService.Id == blockServiceId, nil
	}
	return migrateBlocksInFileGeneric(log, c, bufpool.NewBufPool(), stats, newTimeStats(), progressReportAlert, fmt.Sprintf("%v: migrated", blockServiceId), shouldMigrate, scratchFile, fileId)
}

// Tries to migrate as many blocks as possible from that block service in a certain
// shard.
func migrateBlocksInternal(
	log *log.Logger,
	c *client.Client,
	bufPool *bufpool.BufPool,
	stats *MigrateStats,
	timeStats *timeStats,
	progressReportAlert *log.XmonNCAlert,
	shid msgs.ShardId,
	blockServiceId msgs.BlockServiceId,
) error {
	scratchFile := scratch.NewScratchFile(log, c, shid, fmt.Sprintf("migrating blockservice %v", blockServiceId))
	defer scratchFile.Close()
	filesReq := msgs.BlockServiceFilesReq{BlockServiceId: blockServiceId}
	filesResp := msgs.BlockServiceFilesResp{}
	shouldMigrate := func(blockService *msgs.BlockService, blockSize uint32, block *msgs.FetchedBlock) (bool, error) {
		return blockService.Id == blockServiceId, nil
	}
	blockNotFoundAlert := log.NewNCAlert(time.Hour)
	defer log.ClearNC(blockNotFoundAlert)
	for {
		if err := c.ShardRequest(log, shid, &filesReq, &filesResp); err != nil {
			return fmt.Errorf("error while trying to get files for block service %v: %w", blockServiceId, err)
		}
		if len(filesResp.FileIds) == 0 {
			log.Debug("could not find any file for block service %v, terminating", blockServiceId)
			return nil
		}
		log.Debug("will migrate %d files", len(filesResp.FileIds))
		for _, file := range filesResp.FileIds {
			if file == scratchFile.FileId() {
				continue
			}
			for attempts := 1; ; attempts++ {
				if err := migrateBlocksInFileGeneric(log, c, bufPool, stats, timeStats, progressReportAlert, fmt.Sprintf("%v: migrated", blockServiceId), shouldMigrate, scratchFile, file); err != nil {
					if err == msgs.BLOCK_NOT_FOUND {
						log.RaiseNC(blockNotFoundAlert, "could not migrate blocks in file %v after %v attempts because a block was not found in it. this is probably due to conflicts with other migrations or scrubbing. will retry in one second.", file, attempts)
						time.Sleep(time.Second)
					} else {
						return err
					}
				} else {
					break
				}
			}
		}
		filesReq.StartFrom = filesResp.FileIds[len(filesResp.FileIds)-1] + 1
	}
}

func MigrateBlocks(
	log *log.Logger,
	c *client.Client,
	stats *MigrateStats,
	progressReportAlert *log.XmonNCAlert,
	shid msgs.ShardId,
	blockServiceId msgs.BlockServiceId,
) error {
	timeStats := newTimeStats()
	bufPool := bufpool.NewBufPool()
	if err := migrateBlocksInternal(log, c, bufPool, stats, timeStats, progressReportAlert, shid, blockServiceId); err != nil {
		return err
	}
	printMigrateStats(log, "migrated", c, stats, timeStats, progressReportAlert)
	log.Info("finished migrating blocks out of %v in shard %v, stats: %+v", blockServiceId, shid, stats)
	return nil
}

func MigrateBlocksInAllShards(
	log *log.Logger,
	c *client.Client,
	stats *MigrateStats,
	progressReportAlert *log.XmonNCAlert,
	blockServiceId msgs.BlockServiceId,
) error {
	timeStats := newTimeStats()
	bufPool := bufpool.NewBufPool()
	var wg sync.WaitGroup
	wg.Add(256)
	failed := int32(0)
	for i := 0; i < 256; i++ {
		shid := msgs.ShardId(i)
		go func() {
			if err := migrateBlocksInternal(log, c, bufPool, stats, timeStats, progressReportAlert, shid, blockServiceId); err != nil {
				log.Info("could not migrate block service %v in shard %v: %v", blockServiceId, shid, err)
				atomic.StoreInt32(&failed, 1)
			}
			log.Info("finished migrating blocks out of shard %v", shid)
			wg.Done()
		}()
	}
	wg.Wait()
	printMigrateStats(log, "migrated", c, stats, timeStats, progressReportAlert)
	log.Info("finished migrating blocks out of %v in all shards, stats: %+v", blockServiceId, stats)
	if atomic.LoadInt32(&failed) == 1 {
		return fmt.Errorf("some shards failed to migrate, check logs")
	}
	return nil
}

type fileMigrationResult struct {
	id  msgs.InodeId
	err error
}

const blockServiceRescanInterval = 1 * time.Hour

type migratingBlockService struct {
	scheduledAt          time.Time
	inFlightFetchers     int
	lastFetchCompletedAt time.Time
	// files found so far by the scan in progress
	filesFound uint64
}

type MigratorOptions struct {
	// Files are split between migrators by (fileId>>8) % NumMigrators, like
	// destruct-files. This migrator takes the ones equal to MigratorIdx.
	NumMigrators     uint64
	MigratorIdx      uint64
	NumParallelFiles uint32
	LogOnly          bool
	// If set, only block services in this failure domain are migrated.
	FailureDomain string
	LocationId    msgs.Location
	// Use REPLACE_BLOCKS for blocks in decommissioned block services.
	ReplaceDecommissioned bool
	// The delay between scheduling a decomissioned block service and scanning it.
	// Shards findout about decommissioned block services every 30 seconds, so
	// this should be at least 1 minute.
	FirstScanDelay time.Duration
}

type migrator struct {
	log                       *log.Logger
	client                    *client.Client
	numMigrators              uint64
	migratorIdx               uint64
	numParallelFiles          uint64
	stats                     MigrateStats
	blockServicesLock         *sync.RWMutex
	scheduledBlockServices    map[msgs.BlockServiceId]*migratingBlockService
	fileFetchers              [256]chan msgs.BlockServiceId
	fileAggregatorNewFile     chan msgs.InodeId
	fileAggregatoFileFinished chan []fileMigrationResult
	fileMigratorsNewFile      chan []msgs.InodeId
	statsC                    chan MigrateStats
	stopC                     chan bool
	logOnly                   bool
	failureDomainFilter       string
	locationId                msgs.Location
	replaceDecommissioned     bool
	firstScanDelay            time.Duration
}

func Migrator(log *log.Logger, client *client.Client, opts *MigratorOptions) *migrator {
	res := migrator{
		log:                       log,
		client:                    client,
		numMigrators:              opts.NumMigrators,
		migratorIdx:               opts.MigratorIdx,
		numParallelFiles:          uint64(opts.NumParallelFiles),
		blockServicesLock:         &sync.RWMutex{},
		scheduledBlockServices:    map[msgs.BlockServiceId]*migratingBlockService{},
		fileAggregatorNewFile:     make(chan msgs.InodeId, 10000),
		fileAggregatoFileFinished: make(chan []fileMigrationResult, opts.NumParallelFiles),
		fileMigratorsNewFile:      make(chan []msgs.InodeId, opts.NumParallelFiles),
		statsC:                    make(chan MigrateStats, 10),
		stopC:                     make(chan bool),
		logOnly:                   opts.LogOnly,
		failureDomainFilter:       opts.FailureDomain,
		locationId:                opts.LocationId,
		replaceDecommissioned:     opts.ReplaceDecommissioned,
		firstScanDelay:            opts.FirstScanDelay,
	}
	for i := range len(res.fileFetchers) {
		res.fileFetchers[i] = make(chan msgs.BlockServiceId, 500)
	}
	return &res
}

// A block is ours to move if its block service is one the registry told us to
// evacuate (and that passed the failure domain filter, if any).
func (m *migrator) isScheduled(blockService *msgs.BlockService, blockSize uint32, block *msgs.FetchedBlock) (bool, error) {
	m.blockServicesLock.RLock()
	defer m.blockServicesLock.RUnlock()
	state, ok := m.scheduledBlockServices[blockService.Id]
	// A file found by the scan of another block service may also have
	// blocks here, and the shards might not know yet that they can replace
	// them.
	return ok && time.Since(state.scheduledAt) >= m.firstScanDelay, nil
}

func (m *migrator) Run() {
	m.log.Debug("migrator started")
	fetchersWaitGroup := sync.WaitGroup{}
	aggregatorWaitGroup := sync.WaitGroup{}
	migratorsWaitGroup := sync.WaitGroup{}
	m.runFileFetchers(&fetchersWaitGroup)
	m.runFileAggregator(&aggregatorWaitGroup)
	m.runFileMigrators(&migratorsWaitGroup)
	registryResponseAlert := m.log.NewNCAlert(5 * time.Minute)
	registryResponseAlert.SetAppType(log.XMON_DAYTIME)
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()
OUT:
	for {
		select {
		case <-m.stopC:
			m.log.Debug("stop received")
			for _, c := range m.fileFetchers {
				close(c)
			}
			break OUT
		case <-ticker.C:
		}
		m.log.Debug("requesting block services")
		blockServicesResp, err := m.client.RegistryRequest(m.log, &msgs.BlockServicesNeedingMigrationReq{LocationId: m.locationId})
		if err != nil {
			m.log.RaiseNC(registryResponseAlert, "error getting block services from registry: %v", err)
		} else {
			m.log.ClearNC(registryResponseAlert)
			blockServices := blockServicesResp.(*msgs.BlockServicesNeedingMigrationResp)
			scheduled := make([]msgs.BlockServiceId, 0, len(blockServices.BlockServices))
			for _, bs := range blockServices.BlockServices {
				if failureDomain, ok := m.client.GetFailureDomainForBlockService(bs); ok {
					if m.failureDomainFilter != "" && failureDomain.String() != m.failureDomainFilter {
						continue
					}
				}
				scheduled = append(scheduled, bs)
			}
			m.UpdateScheduled(scheduled)
		}
	}
	m.log.Debug("stop received waiting for fetchers to stop")
	fetchersWaitGroup.Wait()
	m.log.Debug("closing aggregator channel and waiting for aggregator")
	close(m.fileAggregatorNewFile)
	aggregatorWaitGroup.Wait()
	m.log.Debug("aggregator stopped, waiting for file migrators to stop")
	migratorsWaitGroup.Wait()
	m.log.Debug("migrator stopped")
}

func (m *migrator) UpdateScheduled(blockServices []msgs.BlockServiceId) {
	wanted := make(map[msgs.BlockServiceId]any, len(blockServices))
	for _, bs := range blockServices {
		wanted[bs] = nil
	}
	toFetch := []msgs.BlockServiceId{}
	m.blockServicesLock.Lock()
	for bs := range m.scheduledBlockServices {
		if _, ok := wanted[bs]; !ok {
			m.log.Info("unscheduling block service %v", bs)
			delete(m.scheduledBlockServices, bs)
		}
	}
	for bs := range wanted {
		state, ok := m.scheduledBlockServices[bs]
		if !ok {
			m.log.Info("scheduling block service %v", bs)
			state = &migratingBlockService{scheduledAt: time.Now()}
			m.scheduledBlockServices[bs] = state
		}
		if state.inFlightFetchers > 0 {
			continue
		}
		if time.Since(state.scheduledAt) < m.firstScanDelay {
			continue
		}
		if time.Since(state.lastFetchCompletedAt) < blockServiceRescanInterval {
			continue
		}
		state.inFlightFetchers = len(m.fileFetchers)
		toFetch = append(toFetch, bs)
	}
	m.blockServicesLock.Unlock()
	for _, bs := range toFetch {
		m.log.Info("dispatching file fetch for block service %v", bs)
		for _, c := range m.fileFetchers {
			c <- bs
		}
	}
}

func (m *migrator) Stop() {
	m.log.Debug("sending stop signal to migrator")
	close(m.stopC)
}

func (m *migrator) MigrationFinishedStats() <-chan MigrateStats {
	return m.statsC
}

func (m *migrator) runFileFetchers(wg *sync.WaitGroup) {
	wg.Add(len(m.fileFetchers))
	for idx, c := range m.fileFetchers {
		go func(shid msgs.ShardId, c <-chan msgs.BlockServiceId) {
			defer wg.Done()
			for {
				blockServiceId, ok := <-c
				if !ok {
					m.log.Debug("received stop signal in fileFetcher for shard %v", shid)
					break
				}
				m.log.Debug("fetching files for block service %v in shard %v", blockServiceId, shid)
				filesReq := msgs.BlockServiceFilesReq{BlockServiceId: blockServiceId, StartFrom: 0}
				filesResp := msgs.BlockServiceFilesResp{}
				shardResponseAlert := m.log.NewNCAlert(5 * time.Minute)
				filesScheduled := uint64(0)
				for {
					if err := m.client.ShardRequest(m.log, shid, &filesReq, &filesResp); err != nil {
						m.log.RaiseNC(shardResponseAlert, "error while trying to get files for block service %v: %w", blockServiceId, err)
						time.Sleep(1 * time.Minute)
						continue
					}
					m.log.ClearNC(shardResponseAlert)
					if len(filesResp.FileIds) == 0 {
						break
					}
					for _, file := range filesResp.FileIds {
						if (uint64(file)>>8)%m.numMigrators != m.migratorIdx {
							continue
						}
						filesScheduled++
						m.fileAggregatorNewFile <- file
					}
					filesReq.StartFrom = filesResp.FileIds[len(filesResp.FileIds)-1] + 1
				}
				m.blockServicesLock.Lock()
				if state, ok := m.scheduledBlockServices[blockServiceId]; ok {
					state.inFlightFetchers--
					state.filesFound += filesScheduled
					if state.inFlightFetchers == 0 {
						state.lastFetchCompletedAt = time.Now()
						m.log.Info("finished scanning block service %v, found %v files for this migrator", blockServiceId, state.filesFound)
						state.filesFound = 0
					}
				}
				m.blockServicesLock.Unlock()
				m.log.Debug("finished fetching files for block service %v in shard %v, scheduled %d files", blockServiceId, shid, filesScheduled)
			}
		}(msgs.ShardId(idx), c)
	}
}

type fileInfo struct {
	id         msgs.InodeId
	errorCount int
}

type filePQ struct {
	pq         []fileInfo
	inodeToIdx map[msgs.InodeId]int
	shardFiles [256]map[msgs.InodeId]struct{}
}

func (pq filePQ) Len() int { return len(pq.pq) }

func (pq filePQ) Less(i, j int) bool {
	if pq.pq[i].errorCount == pq.pq[j].errorCount {
		return pq.pq[i].id > pq.pq[j].id
	}
	return pq.pq[i].errorCount > pq.pq[j].errorCount
}

func (pq *filePQ) Swap(i, j int) {
	pq.pq[i], pq.pq[j] = pq.pq[j], pq.pq[i]
	pq.inodeToIdx[pq.pq[i].id] = i
	pq.inodeToIdx[pq.pq[j].id] = j
}

func (pq *filePQ) Push(x any) {
	n := len(pq.pq)
	item := x.(fileInfo)
	pq.inodeToIdx[item.id] = n
	pq.pq = append(pq.pq, item)
	shid := item.id.Shard()
	if pq.shardFiles[shid] == nil {
		pq.shardFiles[shid] = make(map[msgs.InodeId]struct{})
	}
	pq.shardFiles[shid][item.id] = struct{}{}
}

func (pq *filePQ) Pop() any {
	old := pq.pq
	n := len(old)
	item := old[n-1]
	delete(pq.inodeToIdx, item.id)
	delete(pq.shardFiles[item.id.Shard()], item.id)
	pq.pq = old[0 : n-1]
	return item
}

// Adds queued files in the same shard as the first one to the group, up to n
// files in all.
func (pq *filePQ) popShard(group []msgs.InodeId, n int) []msgs.InodeId {
	for file := range pq.shardFiles[group[0].Shard()] {
		if len(group) >= n {
			break
		}
		heap.Remove(pq, pq.inodeToIdx[file])
		group = append(group, file)
	}
	return group
}

func (m *migrator) runFileAggregator(wg *sync.WaitGroup) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer m.closeMigrators()
		ticker := time.NewTicker(1 * time.Minute)
		defer ticker.Stop()
		timeStats := newTimeStats()
		totalInProgress := uint64(0)
		groupsInProgress := uint64(0)
		queue := filePQ{inodeToIdx: make(map[msgs.InodeId]int)}
		heap.Init(&queue)
		inProgressFiles := map[msgs.InodeId]int{}
		pushMoreWork := func() {
			for groupsInProgress < m.numParallelFiles && queue.Len() > 0 {
				group := []msgs.InodeId{heap.Pop(&queue).(fileInfo).id}
				if m.replaceDecommissioned {
					// Files almost always have a single block on a given block
					// service, so it takes many files to fill a batch.
					group = queue.popShard(group, msgs.MAX_REPLACE_BLOCKS)
				}
				for _, file := range group {
					totalInProgress++
					inProgressFiles[file] = 1
				}
				groupsInProgress++
				m.fileMigratorsNewFile <- group
			}
		}
		inProgressAlert := m.log.NewNCAlert(1 * time.Minute)
		inProgressAlert.SetAppType(log.XMON_NEVER)
		for {
			select {
			case newFileId, ok := <-m.fileAggregatorNewFile:
				if !ok {
					m.log.Debug("received stop in fileAggregator")
					return
				}
				if m.logOnly {
					m.log.Info("would migrate file %v but logOnly set", newFileId)
					continue
				}
				if errorCount, ok := inProgressFiles[newFileId]; ok {
					inProgressFiles[newFileId] = errorCount + 1
				} else {
					idx, ok := queue.inodeToIdx[newFileId]
					if !ok {
						heap.Push(&queue, fileInfo{newFileId, 1})
						m.stats.FilesToMigrate++
						pushMoreWork()
					} else {
						queue.pq[idx].errorCount++
						heap.Fix(&queue, idx)
					}
				}
			case fileResults, ok := <-m.fileAggregatoFileFinished:
				if !ok {
					return
				}
				groupsInProgress--
				failed := []msgs.InodeId{}
				for _, fileResult := range fileResults {
					totalInProgress--
					m.stats.FilesToMigrate--
					errorCount := inProgressFiles[fileResult.id] - 1
					if errorCount > 0 {
						// we saw the file again in another block service while it was processed
						// queue it again
						heap.Push(&queue, fileInfo{fileResult.id, errorCount})
						m.stats.FilesToMigrate++
					} else {
						delete(inProgressFiles, fileResult.id)
					}
					if fileResult.err != nil && errorCount == 0 {
						failed = append(failed, fileResult.id)
					}
				}
				pushMoreWork()
				for _, file := range failed {
					m.fileAggregatorNewFile <- file
				}
			case <-ticker.C:
				if m.stats.FilesToMigrate == 0 {
					if m.stats.MigratedFiles != 0 && len(m.statsC) < 10 {
						m.log.Debug("migration finished sending out stats")
						m.statsC <- m.stats
					} else {
						m.log.Debug("no migrations in progress")
					}
					m.log.ClearNC(inProgressAlert)
					m.stats = MigrateStats{}
					timeStats = newTimeStats()
				} else {
					printMigrateStats(m.log, fmt.Sprintf("migrating: files: %v/%v (in progress/remaining). ", totalInProgress, m.stats.FilesToMigrate), m.client, &m.stats, timeStats, inProgressAlert)
				}
			}
		}
	}()
}

func (m *migrator) closeMigrators() {
	m.log.Debug("stopping fileMigrators")
	close(m.fileMigratorsNewFile)
}

func (m *migrator) runFileMigrators(wg *sync.WaitGroup) {
	bufPool := bufpool.NewBufPool()
	for range m.numParallelFiles {
		wg.Go(func() {
			var scratchFiles [256]scratch.ScratchFile
			blockNotFoundAlert := m.log.NewNCAlert(time.Hour)
			defer func() {
				for _, tmpFile := range scratchFiles {
					if tmpFile == nil {
						continue
					}
					tmpFile.Close()
				}
			}()
			for files := range m.fileMigratorsNewFile {
				shid := files[0].Shard()
				if scratchFiles[shid] == nil {
					scratchFiles[shid] = scratch.NewScratchFile(m.log, m.client, shid, fmt.Sprintf("migrator for blockservices in shard %v", shid))
				}
				tmpFile := scratchFiles[shid]

				if m.replaceDecommissioned {
					errs := replaceDecommissionedBlocks(m.log, m.client, bufPool, &m.stats, tmpFile, files, m.locationId, m.isScheduled)
					results := make([]fileMigrationResult, len(files))
					for i, file := range files {
						if errs[i] != nil {
							m.log.Info("could not migrate file %v in shard %v: %v", file, shid, errs[i])
						}
						results[i] = fileMigrationResult{file, errs[i]}
					}
					m.fileAggregatoFileFinished <- results
					continue
				}

				file := files[0]
				err := error(nil)
				for {
					if err = migrateBlocksInFileGeneric(m.log, m.client, bufPool, &m.stats, nil, nil, "", m.isScheduled, tmpFile, file); err == nil {
						break
					}
					if err != msgs.BLOCK_NOT_FOUND {
						m.log.Info("could not migrate file %v in shard %v: %v", file, shid, err)
						break
					}
					m.log.RaiseNC(blockNotFoundAlert, "could not migrate blocks in file %v because a block was not found in it. this is probably due to conflicts with other migrations or scrubbing. will retry in one second.", file)
					time.Sleep(time.Second)
				}
				m.log.ClearNC(blockNotFoundAlert)
				m.fileAggregatoFileFinished <- []fileMigrationResult{{file, err}}
			}
		})
	}

}
