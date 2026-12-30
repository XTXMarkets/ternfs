// Copyright 2025 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

#include "RegistryDB.hpp"
#include "Assert.hpp"
#include "Bincode.hpp"
#include "Env.hpp"
#include "LogsDB.hpp"
#include "Msgs.hpp"
#include "MsgsGen.hpp"
#include "RegistryDBData.hpp"
#include "RegistryDBLogEntry.hpp"
#include "RocksDBUtils.hpp"
#include "Time.hpp"
#include <rocksdb/db.h>
#include <rocksdb/write_batch.h>
#include <algorithm>
#include <unordered_map>
#include <unordered_set>
#include <vector>

static constexpr auto REGISTRY_CF_NAME = "registry";
static constexpr auto LOCATIONS_CF_NAME = "locations";
static constexpr auto SHARDS_CF_NAME = "shards";
static constexpr auto CDC_CF_NAME = "cdc";
static constexpr auto BLOCKSERVICES_CF_NAME = "blockservices";
static constexpr auto LAST_SERVICE_HEARTBEAT_CF_NAME = "last_heartbeat";
static constexpr auto WRITABLE_BLOCKSERVICES_CF_NAME = "writable_blockservices";

std::vector<rocksdb::ColumnFamilyDescriptor>
RegistryDB::getColumnFamilyDescriptors() {
    // Every heartbeat rewrites the whole value and readers scan the full CF per batch.
    // Flush about once per heartbeat round and compact right away, so scans don't
    // skip a pile of old versions of each key.
    rocksdb::ColumnFamilyOptions blockServicesOptions;
    blockServicesOptions.write_buffer_size = 8 << 20;
    blockServicesOptions.level0_file_num_compaction_trigger = 1;

    return {
        {rocksdb::kDefaultColumnFamilyName, {}},
        {REGISTRY_CF_NAME, {}},
        {LOCATIONS_CF_NAME, {}},
        {SHARDS_CF_NAME, {}},
        {CDC_CF_NAME, {}},
        {BLOCKSERVICES_CF_NAME, blockServicesOptions},
        {LAST_SERVICE_HEARTBEAT_CF_NAME, {}},
        {WRITABLE_BLOCKSERVICES_CF_NAME, {}},
    };
}

RegistryDB::RegistryDB(Logger &logger, std::shared_ptr<XmonAgent> &xmon, const RegistryOptions& options, const SharedRocksDB &sharedDB) :
    _options(options), _env(logger, xmon, "RegistryDB"),
    _lastCalculatedShardBlockServices(0),
     _db(sharedDB.db()),
    _defaultCf(sharedDB.getCF(rocksdb::kDefaultColumnFamilyName)),
    _registryCf(sharedDB.getCF(REGISTRY_CF_NAME)),
    _locationsCf(sharedDB.getCF(LOCATIONS_CF_NAME)),
    _shardsCf(sharedDB.getCF(SHARDS_CF_NAME)),
    _cdcCf(sharedDB.getCF(CDC_CF_NAME)),
    _blockServicesCf(sharedDB.getCF(BLOCKSERVICES_CF_NAME)),
    _lastHeartBeatCf(sharedDB.getCF(LAST_SERVICE_HEARTBEAT_CF_NAME)),
    _writableBlockServicesCf(sharedDB.getCF(WRITABLE_BLOCKSERVICES_CF_NAME))
{
    LOG_INFO(_env, "opening Registry RocksDB");
    _initDb();
}

void RegistryDB::close() {
    LOG_INFO(_env, "closing RegistryDB, lastAppliedLogEntry(%s)", lastAppliedLogEntry());
}

struct ReloadState {
    bool locations;
    bool registry;
    bool shards;
    bool cdc;
    bool blockServices;
    ReloadState() : locations(false), registry(false), shards(false), cdc(false), blockServices(false) {}
};

static bool addressesIntersect(const AddrsInfo& currentAddr, const AddrsInfo& newAddr) {
    if (currentAddr.addrs[0].ip.data[0] == 0 && currentAddr.addrs[1].ip.data[0] == 0) {
        // we allow address to be set if current is empty
        return true;
    }
    for (auto& cur : currentAddr.addrs) {
        if (cur.ip.data[0] == 0) {
            continue;
        }
        for(auto& n : newAddr.addrs) {
            if (cur.ip == n.ip) {
                return true;
            }
        }
    }
    return false;
}


static void wipeRegistryPorts(rocksdb::WriteBatch& batch, rocksdb::DB* db, rocksdb::ColumnFamilyHandle* cf) {
    auto* it = db->NewIterator(rocksdb::ReadOptions(), cf);
    for (it->SeekToFirst(); it->Valid(); it->Next()) {
        FullRegistryInfo info;
        readRegistryInfo(it->key(), it->value(), info);
        for (auto& addr : info.addrs.addrs) {
            addr.port = 0;
        }
        writeRegistryInfo(batch, cf, info);
    }
    ROCKS_DB_CHECKED(it->status());
    delete it;
}

static void wipeShardPorts(rocksdb::WriteBatch& batch, rocksdb::DB* db, rocksdb::ColumnFamilyHandle* cf) {
    auto* it = db->NewIterator(rocksdb::ReadOptions(), cf);
    for (it->SeekToFirst(); it->Valid(); it->Next()) {
        FullShardInfo info;
        readShardInfo(it->key(), it->value(), info);
        for (auto& addr : info.addrs.addrs) {
            addr.port = 0;
        }
        writeShardInfo(batch, cf, info);
    }
    ROCKS_DB_CHECKED(it->status());
    delete it;
}

static void wipeCdcPorts(rocksdb::WriteBatch& batch, rocksdb::DB* db, rocksdb::ColumnFamilyHandle* cf) {
    auto* it = db->NewIterator(rocksdb::ReadOptions(), cf);
    for (it->SeekToFirst(); it->Valid(); it->Next()) {
        CdcInfo info;
        readCdcInfo(it->key(), it->value(), info);
        for (auto& addr : info.addrs.addrs) {
            addr.port = 0;
        }
        writeCdcInfo(batch, cf, info);
    }
    ROCKS_DB_CHECKED(it->status());
    delete it;
}

static void wipeBlockServicePorts(rocksdb::WriteBatch& batch, rocksdb::DB* db,
    rocksdb::ColumnFamilyHandle* blockServiceCf, rocksdb::ColumnFamilyHandle* writableBlockServiceCf, rocksdb::ColumnFamilyHandle* lastHeartBeatCf)
{
    auto* it = db->NewIterator(rocksdb::ReadOptions(), blockServiceCf);
    auto now = ternNow();
    for (it->SeekToFirst(); it->Valid(); it->Next()) {
        FullBlockServiceInfo info;
        readBlockServiceInfo(it->key(), it->value(), info);
        if (info.flags == BlockServiceFlags::DECOMMISSIONED) {
            continue;
        }
        for (auto& addr : info.addrs.addrs) {
            addr.port = 0;
        }
        StaticValue<WritableBlockServiceKey> writableKey;
        StaticValue<LastHeartBeatKey> lastHeartBeat;
        bool wasWritable = false;
        if (blockServiceFlagsWritable(info.flags) && info.availableBytes > 0) {
            blockServiceToWritableBlockServiceKey(info, writableKey());
            batch.Delete(writableBlockServiceCf, writableKey.toSlice());
        }
        blockServiceToLastHeartBeat(info, lastHeartBeat());
        batch.Delete(lastHeartBeatCf, lastHeartBeat.toSlice());
        info.flags = info.flags | BlockServiceFlags::STALE;
        info.lastInfoChange = now;
        writeBlockServiceInfo(batch, blockServiceCf, info);
    }
    ROCKS_DB_CHECKED(it->status());
    delete it;
}

void RegistryDB::processLogEntries(std::vector<LogsDBLogEntry>& logEntries, std::vector<RegistryDBWriteResult>& writeResults) {
    auto expectedLogEntry = lastAppliedLogEntry();
    std::unordered_map<uint64_t, FullBlockServiceInfo> updatedBlocks;
    bool writableChanged = false;
    rocksdb::WriteBatch writeBatch;
    ReloadState toReload{};
    TernTime lastRequestTime{};
    for (auto &entry : logEntries) {
        ALWAYS_ASSERT(entry.idx == ++expectedLogEntry, "log entry index mismatch");
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        RegistryDBLogEntry logEntry;
        logEntry.unpack(buf);
        buf.ensureFinished();
        auto requestTime = logEntry.entryTime;
        lastRequestTime = std::max(lastRequestTime, requestTime);
        // entry times are wall clock, heartbeats written below the cursor would never go stale
        _staleScanFrom = std::min(_staleScanFrom, requestTime.ns);
        uint8_t reqOffset = 0;
        for (auto &reqContainer : logEntry.requests.els) {
            auto& res = writeResults.emplace_back();
            res.idx.logIdx = entry.idx;
            res.idx.offset = reqOffset++;
            res.kind = reqContainer.kind();
            res.err = TernError::NO_ERROR;
            switch (res.kind) {
            case RegistryMessageKind::CREATE_LOCATION: {
                auto& req = reqContainer.getCreateLocation();
                StaticValue<LocationInfoKey> key;
                std::string value;
                key().setLocationId(req.id);
                auto status = _db->Get({}, _locationsCf, key.toSlice(), &value);
                if (status != rocksdb::Status::NotFound()) {
                    ROCKS_DB_CHECKED(status);
                    res.err = TernError::LOCATION_EXISTS;
                    break;
                }
                LocationInfo newLocation;
                newLocation.id = req.id;
                newLocation.name = req.name;
                writeLocationInfo(writeBatch, _locationsCf, newLocation);
                initializeShardsForLocation(writeBatch, _shardsCf, req.id);
                initializeCdcForLocation(writeBatch, _cdcCf, req.id);
                toReload.locations = toReload.registry = toReload.shards = toReload.cdc = true;
                break;
            }
            case RegistryMessageKind::RENAME_LOCATION: {
                auto& req = reqContainer.getRenameLocation();
                StaticValue<LocationInfoKey> key;
                std::string value;
                key().setLocationId(req.id);
                auto status = _db->Get({}, _locationsCf, key.toSlice(), &value);
                if (status == rocksdb::Status::NotFound()) {
                    LOG_DEBUG(_env, "unknown location in req %s", req);
                    res.err = TernError::LOCATION_NOT_FOUND;
                    break;
                }
                ROCKS_DB_CHECKED(status);
                LocationInfo newLocation;
                newLocation.id = req.id;
                newLocation.name = req.name;
                writeLocationInfo(writeBatch, _locationsCf, newLocation);
                toReload.locations = true;
                break;
            }
            case RegistryMessageKind::REGISTER_SHARD: {
                auto& req = reqContainer.getRegisterShard();
                StaticValue<ShardInfoKey> key;
                std::string value;
                key().setLocationId(req.location);
                key().setReplicaId(req.shrid.replicaId());
                key().setShardId(req.shrid.shardId().u8);
                auto status = _db->Get({}, _shardsCf, key.toSlice(), &value);
                if (status == rocksdb::Status::NotFound()) {
                    LOG_DEBUG(_env, "unknown shard replica in req %s", req);
                    res.err = TernError::INVALID_REPLICA;
                    break;
                }
                ROCKS_DB_CHECKED(status);
                FullShardInfo info;
                readShardInfo(key.toSlice(), value, info);
                if (_options.enforceStableIp && (!addressesIntersect(info.addrs, req.addrs))) {
                    res.err = TernError::DIFFERENT_ADDRS_INFO;
                    break;
                }
                if (_options.enforceStableLeader && info.isLeader != req.isLeader) {
                    res.err = TernError::LEADER_PREEMPTED;
                    break;
                }
                StaticValue<LastHeartBeatKey> lastHeartBeat;
                shardToLastHeartBeat(info, lastHeartBeat());
                writeBatch.Delete(_lastHeartBeatCf, lastHeartBeat.toSlice());
                if (!info.isLeader && req.isLeader) {
                    for (ReplicaId r = 0; r.u8 < LogsDB::REPLICA_COUNT; ++r.u8) {
                        if (r == req.shrid.replicaId()) continue;
                        StaticValue<ShardInfoKey> otherKey;
                        otherKey().setLocationId(req.location);
                        otherKey().setShardId(req.shrid.shardId().u8);
                        otherKey().setReplicaId(r);
                        std::string otherValue;
                        auto otherStatus = _db->Get({}, _shardsCf, otherKey.toSlice(), &otherValue);
                        if (otherStatus == rocksdb::Status::NotFound()) continue;
                        ROCKS_DB_CHECKED(otherStatus);
                        FullShardInfo otherInfo;
                        readShardInfo(otherKey.toSlice(), otherValue, otherInfo);
                        if (otherInfo.isLeader) {
                            otherInfo.isLeader = false;
                            writeShardInfo(writeBatch, _shardsCf, otherInfo);
                        }
                    }
                }
                // a restarting leader registers as non-leader first; it keeps the flag until another replica takes it
                info.isLeader = info.isLeader || req.isLeader;
                info.addrs = req.addrs;
                info.lastSeen = requestTime;
                shardToLastHeartBeat(info, lastHeartBeat());
                writeBatch.Put(_lastHeartBeatCf, lastHeartBeat.toSlice(),{});
                writeShardInfo(writeBatch, _shardsCf, info);
                break;
            }
            case RegistryMessageKind::REGISTER_CDC:  {
                auto& req = reqContainer.getRegisterCdc();
                StaticValue<CdcInfoKey> key;
                std::string value;
                key().setLocationId(req.location);
                key().setReplicaId(req.replica);
                auto status = _db->Get({}, _cdcCf, key.toSlice(), &value);
                if (status == rocksdb::Status::NotFound()) {
                    LOG_DEBUG(_env, "unknown cdc replica in req %s", req);
                    res.err = TernError::INVALID_REPLICA;
                    break;
                }
                ROCKS_DB_CHECKED(status);
                CdcInfo info;
                readCdcInfo(key.toSlice(), value, info);
                if (_options.enforceStableIp && (!addressesIntersect(info.addrs, req.addrs))) {
                    res.err = TernError::DIFFERENT_ADDRS_INFO;
                    break;
                }
                if (_options.enforceStableLeader && info.isLeader != req.isLeader) {
                    res.err = TernError::LEADER_PREEMPTED;
                    break;
                }
                StaticValue<LastHeartBeatKey> lastHeartBeat;
                cdcToLastHeartBeat(info, lastHeartBeat());
                writeBatch.Delete(_lastHeartBeatCf, lastHeartBeat.toSlice());
                if (!info.isLeader && req.isLeader) {
                    for (ReplicaId r = 0; r.u8 < LogsDB::REPLICA_COUNT; ++r.u8) {
                        if (r == req.replica) continue;
                        StaticValue<CdcInfoKey> otherKey;
                        otherKey().setLocationId(req.location);
                        otherKey().setReplicaId(r);
                        std::string otherValue;
                        auto otherStatus = _db->Get({}, _cdcCf, otherKey.toSlice(), &otherValue);
                        if (otherStatus == rocksdb::Status::NotFound()) continue;
                        ROCKS_DB_CHECKED(otherStatus);
                        CdcInfo otherInfo;
                        readCdcInfo(otherKey.toSlice(), otherValue, otherInfo);
                        if (otherInfo.isLeader) {
                            otherInfo.isLeader = false;
                            writeCdcInfo(writeBatch, _cdcCf, otherInfo);
                        }
                    }
                }
                info.isLeader = info.isLeader || req.isLeader;
                info.addrs = req.addrs;
                info.lastSeen = requestTime;
                cdcToLastHeartBeat(info, lastHeartBeat());
                writeBatch.Put(_lastHeartBeatCf, lastHeartBeat.toSlice(),{});
                writeCdcInfo(writeBatch, _cdcCf, info);
                break;
            }
            case RegistryMessageKind::SET_BLOCK_SERVICE_FLAGS: {
                auto& req = reqContainer.getSetBlockServiceFlags();
                auto bsIt = updatedBlocks.find(req.id.u64);
                FullBlockServiceInfo info;
                StaticValue<BlockServiceInfoKey> key;
                key().setId(req.id.u64);
                if (bsIt == updatedBlocks.end()) {
                    std::string value;
                    auto status = _db->Get({}, _blockServicesCf, key.toSlice(), &value);
                    if (status == rocksdb::Status::NotFound()) {
                        LOG_DEBUG(_env, "unknown block service in req %s", req);
                        res.err = TernError::BLOCK_SERVICE_NOT_FOUND;
                        break;
                    }
                    ROCKS_DB_CHECKED(status);
                    readBlockServiceInfo(key.toSlice(), value, info);
                } else {
                    info = bsIt->second;
                }
                if ((info.flags & BlockServiceFlags::DECOMMISSIONED) != BlockServiceFlags::EMPTY) {
                    // no updates allowed to decomissioned services do nothing
                    break;
                }
                if ((req.flags & BlockServiceFlags::DECOMMISSIONED & (BlockServiceFlags) req.flagsMask) != BlockServiceFlags::EMPTY) {
                    // no longer track staleness
                    StaticValue<LastHeartBeatKey> lastHeartBeat;
                    blockServiceToLastHeartBeat(info, lastHeartBeat());
                    writeBatch.Delete(_lastHeartBeatCf, lastHeartBeat.toSlice());
                    // DECOMMISSIONED service looses other flags
                    info.flags = BlockServiceFlags::DECOMMISSIONED;
                } else {
                    info.flags = (info.flags & ~(BlockServiceFlags)req.flagsMask) | (req.flags & (BlockServiceFlags) req.flagsMask);
                }
                info.lastInfoChange = requestTime;
                writeBlockServiceInfo(writeBatch, _blockServicesCf, info);
                updatedBlocks[info.id.u64] = info;
                break;
            }
            case RegistryMessageKind::REGISTER_BLOCK_SERVICES: {
                auto& req = reqContainer.getRegisterBlockServices();
                if (_options.enforceStableBlockServicePath) {
                    for (auto& newInfo : req.blockServices.els) {
                        auto bsIt = updatedBlocks.find(newInfo.id.u64);
                        FullBlockServiceInfo info;
                        if (bsIt == updatedBlocks.end()) {
                            StaticValue<BlockServiceInfoKey> key;
                            key().setId(newInfo.id.u64);
                            std::string value;
                            auto status = _db->Get({}, _blockServicesCf, key.toSlice(), &value);
                            if (status == rocksdb::Status::NotFound()) {
                                continue;
                            }
                            ROCKS_DB_CHECKED(status);
                            readBlockServiceInfo(key.toSlice(), value, info);
                        } else {
                            info = bsIt->second;
                        }
                        if (info.flags != BlockServiceFlags::DECOMMISSIONED && info.path != newInfo.path) {
                            res.err = TernError::INCONSISTENT_BLOCK_SERVICE_REGISTRATION;
                            break;
                        }
                    }
                    if (res.err != TernError::NO_ERROR) {
                        break;
                    }
                }
                for(auto& newInfo : req.blockServices.els) {
                    auto bsIt = updatedBlocks.find(newInfo.id.u64);
                    FullBlockServiceInfo info;
                    bool newService = false;
                    StaticValue<BlockServiceInfoKey> key;
                    key().setId(newInfo.id.u64);
                    if (bsIt == updatedBlocks.end()) {
                        std::string value;
                        auto status = _db->Get({}, _blockServicesCf, key.toSlice(), &value);
                        if (status == rocksdb::Status::NotFound()) {
                            info.id = newInfo.id;
                            info.locationId = newInfo.locationId;
                            info.addrs = newInfo.addrs;
                            info.storageClass = newInfo.storageClass;
                            info.failureDomain = newInfo.failureDomain;
                            info.secretKey = newInfo.secretKey;
                            info.flags = BlockServiceFlags::EMPTY;
                            info.firstSeen = info.lastInfoChange = requestTime;
                            info.hasFiles = false;
                            info.path = newInfo.path;
                            newService = true;
                        } else {
                            ROCKS_DB_CHECKED(status);
                            readBlockServiceInfo(key.toSlice(), value, info);
                        }
                    } else {
                        info = bsIt->second;
                    }
                    if (info.flags == BlockServiceFlags::DECOMMISSIONED) {
                        // no updates to decommissioned services
                        continue;
                    }
                    StaticValue<WritableBlockServiceKey> writableKey;
                    StaticValue<LastHeartBeatKey> lastHeartBeat;
                    bool wasWritable = false;
                    if (!newService) {
                        if (blockServiceFlagsWritable(info.flags) && info.availableBytes > 0) {
                            wasWritable = true;
                            blockServiceToWritableBlockServiceKey(info, writableKey());
                            writeBatch.Delete(_writableBlockServicesCf, writableKey.toSlice());
                        }
                        blockServiceToLastHeartBeat(info, lastHeartBeat());
                        writeBatch.Delete(_lastHeartBeatCf, lastHeartBeat.toSlice());
                    }
                    if(info.addrs != newInfo.addrs) {
                        info.addrs = newInfo.addrs;
                        info.lastInfoChange = requestTime;
                    }
                    if (info.path != newInfo.path) {
                        info.path = newInfo.path;
                        info.lastInfoChange = requestTime;
                    }
                    if ((info.flags & BlockServiceFlags::STALE) != BlockServiceFlags::EMPTY ) {
                        info.flags = info.flags & ~BlockServiceFlags::STALE;
                        info.lastInfoChange = requestTime;
                    }
                    info.lastSeen = requestTime;
                    info.capacityBytes = newInfo.capacityBytes;
                    info.availableBytes = newInfo.availableBytes;
                    info.blocks = newInfo.blocks;
                    bool nowWritable = false;
                    if (blockServiceFlagsWritable(info.flags) && info.availableBytes > 0 && (requestTime - info.firstSeen >= _options.blockServiceUsageDelay)) {
                        nowWritable = true;
                        blockServiceToWritableBlockServiceKey(info, writableKey());
                        writeBatch.Put(_writableBlockServicesCf, writableKey.toSlice(), {});
                    }
                    if (wasWritable != nowWritable) {
                        info.lastInfoChange = requestTime;
                        writableChanged = true;
                    }
                    blockServiceToLastHeartBeat(info, lastHeartBeat());
                    writeBatch.Put(_lastHeartBeatCf, lastHeartBeat.toSlice(),{});
                    writeBlockServiceInfo(writeBatch, _blockServicesCf, info);
                    updatedBlocks[info.id.u64] = info;
                }
                break;
            }
            case RegistryMessageKind::REGISTER_REGISTRY: {
                auto& req = reqContainer.getRegisterRegistry();

                StaticValue<RegistryReplicaInfoKey> key;
                std::string value;
                key().setReplicaId(req.replicaId);
                key().setLocationId(req.location);
                auto status = _db->Get({}, _registryCf, key.toSlice(), &value);
                if (status == rocksdb::Status::NotFound()) {
                    LOG_ERROR(_env, "unknown registry replica in req %s", req);
                    res.err = TernError::INVALID_REPLICA;
                    break;
                }
                ROCKS_DB_CHECKED(status);
                FullRegistryInfo info;
                readRegistryInfo(key.toSlice(), value, info);
                if (_options.enforceStableIp && (!addressesIntersect(info.addrs, req.addrs))) {
                    res.err = TernError::DIFFERENT_ADDRS_INFO;
                    break;
                }
                if (_options.enforceStableLeader && info.isLeader != req.isLeader) {
                    res.err = TernError::LEADER_PREEMPTED;
                    break;
                }
                StaticValue<LastHeartBeatKey> lastHeartBeat;
                registryToLastHeartBeat(info, lastHeartBeat());
                writeBatch.Delete(_lastHeartBeatCf, lastHeartBeat.toSlice());
                info.isLeader = req.isLeader;
                info.addrs = req.addrs;
                info.lastSeen = requestTime;
                registryToLastHeartBeat(info, lastHeartBeat());
                writeBatch.Put(_lastHeartBeatCf, lastHeartBeat.toSlice(),{});
                writeRegistryInfo(writeBatch, _registryCf, info);
                break;
            }
            case RegistryMessageKind::DECOMMISSION_BLOCK_SERVICE: {
                auto& req = reqContainer.getDecommissionBlockService();
                auto bsIt = updatedBlocks.find(req.id.u64);
                FullBlockServiceInfo info;
                StaticValue<BlockServiceInfoKey> key;
                key().setId(req.id.u64);
                if (bsIt == updatedBlocks.end()) {
                    std::string value;
                    auto status = _db->Get({}, _blockServicesCf, key.toSlice(), &value);
                    if (status == rocksdb::Status::NotFound()) {
                        LOG_ERROR(_env, "unknown block service in req %s", req);
                        res.err = TernError::BLOCK_SERVICE_NOT_FOUND;
                        break;
                    }
                    ROCKS_DB_CHECKED(status);
                    readBlockServiceInfo(key.toSlice(), value, info);
                } else {
                    info = bsIt->second;
                }
                if ((info.flags & BlockServiceFlags::DECOMMISSIONED) != BlockServiceFlags::EMPTY) {
                    // no updates allowed to decomissioned services do nothing
                    break;
                }
                if (blockServiceFlagsWritable(info.flags) && info.availableBytes > 0) {
                    StaticValue<WritableBlockServiceKey> writableKey;
                    writableChanged = true;
                    blockServiceToWritableBlockServiceKey(info, writableKey());
                    writeBatch.Delete(_writableBlockServicesCf, writableKey.toSlice());
                }
                // no longer track staleness
                StaticValue<LastHeartBeatKey> lastHeartBeat;
                blockServiceToLastHeartBeat(info, lastHeartBeat());
                writeBatch.Delete(_lastHeartBeatCf, lastHeartBeat.toSlice());

                // DECOMMISSIONED service looses other flags
                info.flags = BlockServiceFlags::DECOMMISSIONED;
                info.lastInfoChange = requestTime;
                writeBlockServiceInfo(writeBatch, _blockServicesCf, info);
                updatedBlocks[info.id.u64] = info;
                break;
            }
            case RegistryMessageKind::MOVE_SHARD_LEADER: {
                auto& req = reqContainer.getMoveShardLeader();
                StaticValue<ShardInfoKey> key;
                std::string value;
                key().setLocationId(req.location);
                key().setReplicaId(req.shrid.replicaId());
                key().setShardId(req.shrid.shardId().u8);
                auto status = _db->Get({}, _shardsCf, key.toSlice(), &value);
                if (status == rocksdb::Status::NotFound()) {
                    LOG_ERROR(_env, "unknown shard replica in req %s", req);
                    res.err = TernError::INVALID_REPLICA;
                    break;
                }
                ROCKS_DB_CHECKED(status);
                FullShardInfo info;
                readShardInfo(key.toSlice(), value, info);
                for (ReplicaId r = 0; r.u8 < LogsDB::REPLICA_COUNT; ++r.u8) {
                    if (r == req.shrid.replicaId()) continue;
                    StaticValue<ShardInfoKey> otherKey;
                    otherKey().setLocationId(req.location);
                    otherKey().setShardId(req.shrid.shardId().u8);
                    otherKey().setReplicaId(r);
                    std::string otherValue;
                    auto otherStatus = _db->Get({}, _shardsCf, otherKey.toSlice(), &otherValue);
                    if (otherStatus == rocksdb::Status::NotFound()) continue;
                    ROCKS_DB_CHECKED(otherStatus);
                    FullShardInfo otherInfo;
                    readShardInfo(otherKey.toSlice(), otherValue, otherInfo);
                    if (otherInfo.isLeader) {
                        otherInfo.isLeader = false;
                        writeShardInfo(writeBatch, _shardsCf, otherInfo);
                    }
                }
                info.isLeader = true;
                writeShardInfo(writeBatch, _shardsCf, info);
                break;
            }
            case RegistryMessageKind::CLEAR_SHARD_INFO: {
                auto& req = reqContainer.getClearShardInfo();
                StaticValue<ShardInfoKey> key;
                std::string value;
                key().setLocationId(req.location);
                key().setReplicaId(req.shrid.replicaId());
                key().setShardId(req.shrid.shardId().u8);
                auto status = _db->Get({}, _shardsCf, key.toSlice(), &value);
                if (status == rocksdb::Status::NotFound()) {
                    LOG_ERROR(_env, "unknown shard replica in req %s", req);
                    res.err = TernError::INVALID_REPLICA;
                    break;
                }
                ROCKS_DB_CHECKED(status);
                FullShardInfo info;
                readShardInfo(key.toSlice(), value, info);
                info.isLeader = false;
                info.addrs.clear();
                writeShardInfo(writeBatch, _shardsCf, info);
                break;
            }
            case RegistryMessageKind::MOVE_CDC_LEADER: {
                auto& req = reqContainer.getMoveCdcLeader();
                StaticValue<CdcInfoKey> key;
                std::string value;
                key().setLocationId(req.location);
                key().setReplicaId(req.replica);
                auto status = _db->Get({}, _cdcCf, key.toSlice(), &value);
                if (status == rocksdb::Status::NotFound()) {
                    LOG_ERROR(_env, "unknown cdc replica in req %s", req);
                    res.err = TernError::INVALID_REPLICA;
                    break;
                }
                ROCKS_DB_CHECKED(status);
                CdcInfo info;
                readCdcInfo(key.toSlice(), value, info);
                for (ReplicaId r = 0; r.u8 < LogsDB::REPLICA_COUNT; ++r.u8) {
                    if (r == req.replica) continue;
                    StaticValue<CdcInfoKey> otherKey;
                    otherKey().setLocationId(req.location);
                    otherKey().setReplicaId(r);
                    std::string otherValue;
                    auto otherStatus = _db->Get({}, _cdcCf, otherKey.toSlice(), &otherValue);
                    if (otherStatus == rocksdb::Status::NotFound()) continue;
                    ROCKS_DB_CHECKED(otherStatus);
                    CdcInfo otherInfo;
                    readCdcInfo(otherKey.toSlice(), otherValue, otherInfo);
                    if (otherInfo.isLeader) {
                        otherInfo.isLeader = false;
                        writeCdcInfo(writeBatch, _cdcCf, otherInfo);
                    }
                }
                info.isLeader = true;
                writeCdcInfo(writeBatch, _cdcCf, info);
                break;
            }
            case RegistryMessageKind::CLEAR_CDC_INFO: {
                auto& req = reqContainer.getClearCdcInfo();
                StaticValue<CdcInfoKey> key;
                std::string value;
                key().setLocationId(req.location);
                key().setReplicaId(req.replica);
                auto status = _db->Get({}, _cdcCf, key.toSlice(), &value);
                if (status == rocksdb::Status::NotFound()) {
                    LOG_ERROR(_env, "unknown cdc replica in req %s", req);
                    res.err = TernError::INVALID_REPLICA;
                    break;
                }
                ROCKS_DB_CHECKED(status);
                CdcInfo info;
                readCdcInfo(key.toSlice(), value, info);
                info.isLeader = false;
                info.addrs.clear();
                writeCdcInfo(writeBatch, _cdcCf, info);
                break;
            }
            case RegistryMessageKind::UPDATE_BLOCK_SERVICE_PATH: {
                auto& req = reqContainer.getUpdateBlockServicePath();
                auto bsIt = updatedBlocks.find(req.id.u64);
                FullBlockServiceInfo info;
                StaticValue<BlockServiceInfoKey> key;
                key().setId(req.id.u64);
                if (bsIt == updatedBlocks.end()) {
                    std::string value;
                    auto status = _db->Get({}, _blockServicesCf, key.toSlice(), &value);
                    if (status == rocksdb::Status::NotFound()) {
                        LOG_ERROR(_env, "unknown block service in req %s", req);
                        res.err = TernError::BLOCK_SERVICE_NOT_FOUND;
                        break;
                    }
                    ROCKS_DB_CHECKED(status);
                    readBlockServiceInfo(key.toSlice(), value, info);
                } else {
                    info = bsIt->second;
                }
                info.path = req.newPath;
                writeBlockServiceInfo(writeBatch, _blockServicesCf, info);
                updatedBlocks[info.id.u64] = info;
                break;
            }
            case RegistryMessageKind::SET_BLOCK_SERVICE_HAS_FILES:
            {
                auto& req = reqContainer.getSetBlockServiceHasFiles();
                auto bsIt = updatedBlocks.find(req.id.u64);
                FullBlockServiceInfo info;
                StaticValue<BlockServiceInfoKey> key;
                key().setId(req.id.u64);
                if (bsIt == updatedBlocks.end()) {
                    std::string value;
                    auto status = _db->Get({}, _blockServicesCf, key.toSlice(), &value);
                    if (status == rocksdb::Status::NotFound()) {
                        LOG_ERROR(_env, "unknown block service in req %s", req);
                        res.err = TernError::BLOCK_SERVICE_NOT_FOUND;
                        break;
                    }
                    ROCKS_DB_CHECKED(status);
                    readBlockServiceInfo(key.toSlice(), value, info);
                } else {
                    info = bsIt->second;
                }
                info.hasFiles = req.hasFiles;
                writeBlockServiceInfo(writeBatch, _blockServicesCf, info);
                updatedBlocks[info.id.u64] = info;
                break;
            }
            default:
                ALWAYS_ASSERT(false);
            }
        }
    }
    writeLastAppliedLogEntry(writeBatch, _defaultCf, expectedLogEntry);
    ROCKS_DB_CHECKED(_db->Write({}, &writeBatch));
    writableChanged = _updateStaleBlockServices(lastRequestTime) || writableChanged;
    _recalculateShardBlockServices(writableChanged);
}

void RegistryDB::_initDb() {
    const auto keyExists =
        [this](rocksdb::ColumnFamilyHandle *cf, const rocksdb::Slice &key) -> bool {
            std::string value;
            auto status = _db->Get({}, cf, key, &value);
            if (status.IsNotFound()) {
            return false;
            } else {
            ROCKS_DB_CHECKED(status);
            return true;
            }
        };

    if (!keyExists(_defaultCf, registryMetadataKey(&LAST_APPLIED_LOG_ENTRY_KEY))) {
        LOG_INFO(_env, "initializing Registry RocksDB");
        rocksdb::WriteBatch batch;
        LOG_INFO(_env, "initializing last applied log entry");
        writeLastAppliedLogEntry(batch, _defaultCf, LogIdx(0));

        LOG_INFO(_env, "initializing default location");
        LocationInfo defaultLocation;
        defaultLocation.id = DEFAULT_LOCATION;
        defaultLocation.name = "default";
        writeLocationInfo(batch, _locationsCf, defaultLocation);

        LOG_INFO(_env, "initializing registries");
        initializeRegistries(batch, _registryCf);

        LOG_INFO(_env, "initializing shards for default location");
        initializeShardsForLocation(batch, _shardsCf, defaultLocation.id);

        LOG_INFO(_env, "initializing cdc for default location");
        initializeCdcForLocation(batch, _cdcCf, defaultLocation.id);

        ROCKS_DB_CHECKED(_db->Write({}, &batch));
        LOG_INFO(_env, "initialized Registry RocksDB");
    }
    if (_options.usingDynamicPorts) {
        LOG_INFO(_env, "wiping dynamic service ports to speed up bootstrap");
        rocksdb::WriteBatch batch;
        wipeRegistryPorts(batch, _db, _registryCf);
        wipeShardPorts(batch, _db,  _shardsCf);
        wipeCdcPorts(batch, _db, _cdcCf);
        wipeBlockServicePorts(batch, _db, _blockServicesCf, _writableBlockServicesCf, _lastHeartBeatCf);
        ROCKS_DB_CHECKED(_db->Write({}, &batch));
    }
    _recalculateShardBlockServices(true);
}

struct BlockServiceState {
    uint32_t blockServiceIdx;
    uint64_t availableBytes;
};

class FdStatus {
public:
    FdStatus(uint32_t id, std::vector<BlockServiceState>& services)
        : _id(id), _services(services), _startOffset(_services.size()),
        _endOffset(_services.size()), _nextToAssign(_services.size()), _assignLoopCount(0) {}

    // we prioritize Fds that have been assigned less often, and then by the next service available bytes
    bool operator<(const FdStatus& oth) const {
        if (_assignLoopCount == oth._assignLoopCount) {
            if (_services[_nextToAssign].availableBytes == oth._services[oth._nextToAssign].availableBytes) {
                return _id < oth._id;
            }
            return oth._services[oth._nextToAssign].availableBytes < _services[_nextToAssign].availableBytes;
        }
        return _assignLoopCount < oth._assignLoopCount;
    }
    void addBlockService(BlockServiceState bs) {
        _services.emplace_back(bs);
        ++_endOffset;
    }
    uint32_t getNextBlockServiceIdx() {
        uint32_t ret = _services[_nextToAssign].blockServiceIdx;
        if (++_nextToAssign == _endOffset) {
            _nextToAssign = _startOffset;
            ++_assignLoopCount;
        }
        return ret;
    }
    uint32_t id() const { return _id; }
private:
    uint32_t _id;
    std::vector<BlockServiceState>& _services;
    uint32_t _startOffset;
    uint32_t _endOffset;
    uint32_t _nextToAssign;
    uint32_t _assignLoopCount;
};

struct ShardFdKey {
    ShardFdKey(uint32_t fdId, ShardId shardId) : raw((uint64_t)fdId << 32 | shardId.u8) {}
    uint64_t raw;

    bool operator==(const ShardFdKey& other) const {
        return raw == other.raw;
    }
};

template <>
struct std::hash<ShardFdKey> {
    std::size_t operator()(const ShardFdKey key) const {
        return std::hash<uint64_t>{}(key.raw);
    }
};

struct ShardBlockServiceCount {
    uint32_t count;
    ShardId shardId;
    bool operator<(const ShardBlockServiceCount& oth) const {
        if (count == oth.count) {
            return shardId.u8 < oth.shardId.u8;
        }
        return count < oth.count;
    }
};

static constexpr uint64_t LOW_CAPACITY_THRESHOLD = 500ULL * 1024 * 1024 * 1024; // 500GB

struct BlockServiceAssignmentStats {
    int blockServicesConsidered;
    int maxBlockServicesPerShard;
    int minBlockServicesPerShard;
    int duplicateBlockServicesAssigned;
    int maxTimesBlockServicePicked;
    int minTimesBlockServicePicked;
    int maxLowBlockCapacityBlockServicePicked;
    int minLowBlockCapacityBlockServicePicked;
};

static BlockServiceAssignmentStats calculateBlockServicesForLocation(
    const std::vector<BlockServiceInfoShort>& blockServices,
    std::vector<FdStatus>& fdStatuses,
    std::vector<BlockServiceState>& serviceStates,
    std::unordered_map<uint8_t, std::vector<BlockServiceInfoShort>>& shardBlockServices,
    uint32_t maxFailureDomainsPerShard)
{
    // Track statistics
    std::unordered_map<uint32_t, int> blockServicePickCount;
    std::unordered_map<uint32_t, int> lowCapacityPickCount;

    auto cmp = []( const FdStatus* a, const FdStatus* b ) {
        return *b < *a;
    };
    std::vector<FdStatus*> fdStatusPtrs;
    fdStatusPtrs.reserve(fdStatuses.size());
    for (auto& fdStatus : fdStatuses) {
            fdStatusPtrs.push_back(&fdStatus);
    }
    std::priority_queue<FdStatus*,std::vector<FdStatus*>, decltype(cmp)> pq(cmp, std::move(fdStatusPtrs));
    std::priority_queue<ShardBlockServiceCount> shardCounts;
    std::unordered_set<ShardFdKey> shardFDUsed;
    fdStatusPtrs.clear();
    for (uint32_t shard = 0; shard < 256; ++shard) {
        shardCounts.push({0, ShardId((uint8_t)shard)});
    }

    // Phase 1: Assign at least 18 block services per shard (one per FD)
    uint32_t targetFailureDomains = std::min((uint32_t)18, (uint32_t)fdStatuses.size());

    // Keep assigning in rounds until we reach the target or run out of services
    while(!pq.empty()) {
        // Get the shard with the fewest services
        if (shardCounts.empty()) break;
        auto shard = shardCounts.top();

        // If the minimum has reached the target, we're done with phase 1
        if (shard.count >= targetFailureDomains) break;

        shardCounts.pop();

        bool assigned = false;
        std::vector<FdStatus*> triedFds;

        // Try to find an FD that this shard hasn't used yet
        while (!pq.empty()) {
            auto* fdStatus = pq.top();
            pq.pop();
            triedFds.push_back(fdStatus);

            auto shardFdKey = ShardFdKey(fdStatus->id(), shard.shardId);
            if (shardFDUsed.find(shardFdKey) == shardFDUsed.end()) {
                // Found unused (shard, FD) combination
                shardFDUsed.insert(shardFdKey);
                uint32_t serviceIdx = fdStatus->getNextBlockServiceIdx();
                shardBlockServices[shard.shardId.u8].push_back(blockServices[serviceIdx]);
                shard.count++;
                assigned = true;

                // Track statistics
                blockServicePickCount[serviceIdx]++;
                if (serviceStates[serviceIdx].availableBytes < LOW_CAPACITY_THRESHOLD) {
                    lowCapacityPickCount[serviceIdx]++;
                }

                break;
            }
        }

        // Return all tried FDs back to priority queue
        for (auto* fds : triedFds) {
            pq.push(fds);
        }

        // Put the shard back
        shardCounts.push(shard);

        // If we couldn't assign, all FDs have been exhausted for this shard
        // Since this is the shard with minimum count, all other shards are also done
        if (!assigned) {
            break;
        }
    }

    // Phase 2: Distribute remaining services evenly across all shards
    // Limit each shard to at most 50 block services per location/storage class
    while (!pq.empty() && !shardCounts.empty()) {
        auto shard = shardCounts.top();
        shardCounts.pop();

        if (shard.count >= maxFailureDomainsPerShard) {
            continue;
        }

        bool assigned = false;
        std::vector<FdStatus*> triedFds;

        while (!pq.empty()) {
            auto* fdStatus = pq.top();
            pq.pop();
            triedFds.push_back(fdStatus);

            auto shardFdKey = ShardFdKey(fdStatus->id(), shard.shardId);
            if (shardFDUsed.find(shardFdKey) == shardFDUsed.end()) {
                // Found unused (shard, FD) combination
                shardFDUsed.insert(shardFdKey);
                uint32_t serviceIdx = fdStatus->getNextBlockServiceIdx();
                shardBlockServices[shard.shardId.u8].push_back(blockServices[serviceIdx]);
                shard.count++;
                assigned = true;

                // Track statistics
                blockServicePickCount[serviceIdx]++;
                if (serviceStates[serviceIdx].availableBytes < LOW_CAPACITY_THRESHOLD) {
                    lowCapacityPickCount[serviceIdx]++;
                }

                break;
            }
        }

        // Return all tried FDs back to priority queue
        for (auto* fds : triedFds) {
            pq.push(fds);
        }

        if (assigned) {
            shardCounts.push(shard);
        } else {
            // No more valid FD assignments possible for this shard
            // Don't put it back in the queue
        }
    }

    // Calculate statistics
    BlockServiceAssignmentStats stats;
    stats.blockServicesConsidered = blockServices.size();
    stats.maxBlockServicesPerShard = 0;
    stats.minBlockServicesPerShard = INT_MAX;
    stats.duplicateBlockServicesAssigned = 0;
    stats.maxTimesBlockServicePicked = 0;
    stats.minTimesBlockServicePicked = INT_MAX;
    stats.maxLowBlockCapacityBlockServicePicked = 0;
    stats.minLowBlockCapacityBlockServicePicked = INT_MAX;

    // Count per-shard stats
    for (const auto& [shardId, shardServices] : shardBlockServices) {
        int count = shardServices.size();
        if (count > 0) {
            stats.maxBlockServicesPerShard = std::max(stats.maxBlockServicesPerShard, count);
            stats.minBlockServicesPerShard = std::min(stats.minBlockServicesPerShard, count);
        }
    }

    // Count pick stats
    for (const auto& [serviceIdx, pickCount] : blockServicePickCount) {
        if (pickCount > 1) {
            stats.duplicateBlockServicesAssigned++;
        }
        stats.maxTimesBlockServicePicked = std::max(stats.maxTimesBlockServicePicked, pickCount);
        stats.minTimesBlockServicePicked = std::min(stats.minTimesBlockServicePicked, pickCount);
    }

    // Count low capacity pick stats
    for (const auto& [serviceIdx, pickCount] : lowCapacityPickCount) {
        stats.maxLowBlockCapacityBlockServicePicked = std::max(stats.maxLowBlockCapacityBlockServicePicked, pickCount);
        stats.minLowBlockCapacityBlockServicePicked = std::min(stats.minLowBlockCapacityBlockServicePicked, pickCount);
    }

    // Handle edge cases where no services were picked
    if (blockServicePickCount.empty()) {
        stats.minTimesBlockServicePicked = 0;
        stats.maxTimesBlockServicePicked = 0;
    }
    if (lowCapacityPickCount.empty()) {
        stats.minLowBlockCapacityBlockServicePicked = 0;
        stats.maxLowBlockCapacityBlockServicePicked = 0;
    }
    if (stats.minBlockServicesPerShard == INT_MAX) {
        stats.minBlockServicesPerShard = 0;
    }

    return stats;
}

void RegistryDB::_recalculateShardBlockServices(bool writableChanged) {
    if (!writableChanged && (ternNow() - _lastCalculatedShardBlockServices < _options.writableBlockServiceUpdateInterval)) {
        return;
    }
    _lastCalculatedShardBlockServices = ternNow();
    for(int i = 0; i < 256; ++i) {
        _shardBlockServices[(uint8_t) i].clear();
    }

    auto *it = _db->NewIterator(rocksdb::ReadOptions(), _writableBlockServicesCf);
    BincodeFixedBytes<16> lastFd;
    LocationId lastLocation = 0;
    uint8_t lastStorageClass = EMPTY_STORAGE;
    std::vector<BlockServiceInfoShort> blockServiceInfos;
    std::vector<BlockServiceState> serviceSpaceAvailable;
    std::vector<FdStatus> fdStatuses;
    FdStatus* currentFd;
    // we want backwards iteration as we want services with more space available first
    for (it->SeekToLast(); it->Valid(); it->Prev()) {
        auto writableKey = ExternalValue<WritableBlockServiceKey>::FromSlice(it->key());
        if (lastLocation != writableKey().locationId() || lastStorageClass != writableKey().storageClass()) {
            if (lastStorageClass != EMPTY_STORAGE) {
                LOG_INFO(_env, "calculating shard block services for location %s storage class %s from %s writable block services in %s failure domains",
                    (int)lastLocation, storageClassName(lastStorageClass), blockServiceInfos.size(), fdStatuses.size());
                if (fdStatuses.size() < 1) {
                    LOG_INFO(_env, "no failure domains for location %s storage class %s",
                        (int)lastLocation, storageClassName(lastStorageClass));
                } else {
                    auto stats = calculateBlockServicesForLocation(blockServiceInfos, fdStatuses, serviceSpaceAvailable, _shardBlockServices, _options.maxFailureDomainsPerShard);
                    LOG_INFO(_env, "calculated shard block services for location %s storage class %s: "
                        "considered %s, max/min per shard %s/%s, duplicates %s, "
                        "max/min picks %s/%s, max/min low capacity picks %s/%s",
                        (int)lastLocation, storageClassName(lastStorageClass),
                        stats.blockServicesConsidered,
                        stats.maxBlockServicesPerShard, stats.minBlockServicesPerShard,
                        stats.duplicateBlockServicesAssigned,
                        stats.maxTimesBlockServicePicked, stats.minTimesBlockServicePicked,
                        stats.maxLowBlockCapacityBlockServicePicked, stats.minLowBlockCapacityBlockServicePicked);
                }
            }

            lastFd.clear();
            lastLocation = writableKey().locationId();
            lastStorageClass = writableKey().storageClass();
            blockServiceInfos.clear();
            serviceSpaceAvailable.clear();
            fdStatuses.clear();
        }
        if (lastFd != writableKey().failureDomain()) {
            lastFd = writableKey().failureDomain();
            currentFd = &fdStatuses.emplace_back( fdStatuses.size(), serviceSpaceAvailable);
        }
        auto id = writableKey().id();
        StaticValue<BlockServiceInfoKey> key;
        key().setId(id);
        std::string value;
        auto status = _db->Get({}, _blockServicesCf, key.toSlice(), &value);
        ROCKS_DB_CHECKED(status);
        FullBlockServiceInfo info;
        readBlockServiceInfo(key.toSlice(), value, info);
        auto& bsShort = blockServiceInfos.emplace_back();
        bsShort.id = id;
        bsShort.locationId = info.locationId;
        bsShort.failureDomain = info.failureDomain;
        bsShort.storageClass = info.storageClass;
        currentFd->addBlockService({(uint32_t)(blockServiceInfos.size() - 1), info.availableBytes});
    }
    if (lastStorageClass != EMPTY_STORAGE && fdStatuses.size() >= 1) {
        auto stats = calculateBlockServicesForLocation(blockServiceInfos, fdStatuses, serviceSpaceAvailable, _shardBlockServices, _options.maxFailureDomainsPerShard);
        LOG_INFO(_env, "calculated shard block services for location %s storage class %s: "
            "considered %s, max/min per shard %s/%s, duplicates %s, "
            "max/min picks %s/%s, max/min low capacity picks %s/%s",
            (int)lastLocation, storageClassName(lastStorageClass),
            stats.blockServicesConsidered,
            stats.maxBlockServicesPerShard, stats.minBlockServicesPerShard,
            stats.duplicateBlockServicesAssigned,
            stats.maxTimesBlockServicePicked, stats.minTimesBlockServicePicked,
            stats.maxLowBlockCapacityBlockServicePicked, stats.minLowBlockCapacityBlockServicePicked);
    }
    ROCKS_DB_CHECKED(it->status());
    delete it;
}

bool RegistryDB::_updateStaleBlockServices(TernTime now) {
    uint64_t staleDelay = _options.staleDelay.ns;
    if (now.ns < staleDelay) {
        return false;
    }
    // Refreshed heartbeats leave tombstones sorted before every live key, so we only
    // look at [cursor, first non stale) instead of walking them from the start each time.
    uint64_t firstNotStale = now.ns - staleDelay + 1;
    if (_staleScanFrom >= firstNotStale) {
        return false;
    }
    StaticValue<LastHeartBeatKey> lowerKey;
    lowerKey().setLastSeen(_staleScanFrom);
    lowerKey().setServiceType(ServiceType::REGISTRY);
    lowerKey()._setServiceBytes(FBytesArr<MAX_SERVICE_KEY_SIZE>{});
    StaticValue<LastHeartBeatKey> upperKey;
    upperKey().setLastSeen(firstNotStale);
    upperKey().setServiceType(ServiceType::REGISTRY);
    upperKey()._setServiceBytes(FBytesArr<MAX_SERVICE_KEY_SIZE>{});
    auto upperBound = upperKey.toSlice();
    rocksdb::ReadOptions readOptions;
    readOptions.iterate_upper_bound = &upperBound;

    rocksdb::WriteBatch writeBatch;
    bool writableChanged = false;
    auto *it = _db->NewIterator(readOptions, _lastHeartBeatCf);
    for (it->Seek(lowerKey.toSlice()); it->Valid(); it->Next()) {
        auto lastHeartBeat = ExternalValue<LastHeartBeatKey>::FromSlice(it->key());
        if (lastHeartBeat()._serviceType() != ServiceType::BLOCK_SERVICE) {
            continue;
        }
        auto serviceBytes = lastHeartBeat()._serviceBytes();
        auto bsKey = ExternalValue<BlockServiceInfoKey>::FromSlice({(char*)serviceBytes.data(), BlockServiceInfoKey::MAX_SIZE});
        writeBatch.Delete(_lastHeartBeatCf, it->key());
        std::string value;
        auto status = _db->Get({}, _blockServicesCf, bsKey.toSlice(), &value);
        ROCKS_DB_CHECKED(status);
        FullBlockServiceInfo info;
        readBlockServiceInfo(bsKey.toSlice(), value, info);
        StaticValue<WritableBlockServiceKey> writableKey;
        if (blockServiceFlagsWritable(info.flags) && info.availableBytes > 0) {
            writableChanged = true;
            blockServiceToWritableBlockServiceKey(info, writableKey());
            writeBatch.Delete(_writableBlockServicesCf, writableKey.toSlice());
        }
        info.flags = info.flags | BlockServiceFlags::STALE;
        info.lastInfoChange = now;
        writeBlockServiceInfo(writeBatch, _blockServicesCf, info);
    }
    ROCKS_DB_CHECKED(it->status());
    delete it;
    ROCKS_DB_CHECKED(_db->Write({}, &writeBatch));
    _staleScanFrom = firstNotStale;
    return writableChanged;
}

LogIdx RegistryDB::lastAppliedLogEntry() const {
    return readLastAppliedLogEntry(_db, _defaultCf);
}

void RegistryDB::updateReplicaInfo(const RegisterRegistryReq& req) {
    std::unique_lock lock(_replicaInfosMutex);
    auto& info = _replicaInfos[req.replicaId.u8];
    auto now = ternNow();
    if (now >= info.lastSeen) {
        info.id = req.replicaId;
        info.locationId = req.location;
        info.isLeader = req.isLeader;
        info.addrs = req.addrs;
        info.lastSeen = now;
    }
}

void RegistryDB::registries(std::vector<FullRegistryInfo>& out) const {
    out.clear();
    auto *it = _db->NewIterator(rocksdb::ReadOptions(), _registryCf);
    for (it->SeekToFirst(); it->Valid(); it->Next()) {
        readRegistryInfo(it->key(), it->value(), out.emplace_back());
    }
    ROCKS_DB_CHECKED(it->status());
    delete it;
    ALWAYS_ASSERT(out.size() == LogsDB::REPLICA_COUNT);

    std::shared_lock lock(_replicaInfosMutex);
    for (auto& r : out) {
        auto& info = _replicaInfos[r.id.u8];
        if (info.lastSeen > r.lastSeen) {
            r = info;
        }
    }
}

void RegistryDB::locations(std::vector<LocationInfo>& out) const {
    out.clear();
    auto *it = _db->NewIterator(rocksdb::ReadOptions(), _locationsCf);
    for (it->SeekToFirst(); it->Valid(); it->Next()) {
        readLocationInfo(it->key(), it->value(), out.emplace_back());
    }
    ROCKS_DB_CHECKED(it->status());
    delete it;
    ALWAYS_ASSERT(!out.empty());
}

void RegistryDB::shards(std::vector<FullShardInfo>& out) const {
    out.clear();
    auto *it = _db->NewIterator(rocksdb::ReadOptions(), _shardsCf);
    for (it->SeekToFirst(); it->Valid(); it->Next()) {
        auto& shard = out.emplace_back();
        readShardInfo(it->key(), it->value(), shard);
    }
    ROCKS_DB_CHECKED(it->status());
    delete it;
    ALWAYS_ASSERT((!out.empty()) && (out.size() % LogsDB::REPLICA_COUNT * ShardId::SHARD_COUNT == 0));
}

void RegistryDB::cdcs(std::vector<CdcInfo>& out) const {
    out.clear();
    auto *it = _db->NewIterator(rocksdb::ReadOptions(), _cdcCf);
    for (it->SeekToFirst(); it->Valid(); it->Next()) {
        readCdcInfo(it->key(), it->value(), out.emplace_back());
    }
    ROCKS_DB_CHECKED(it->status());
    delete it;
    ALWAYS_ASSERT((!out.empty()) && (out.size() % LogsDB::REPLICA_COUNT == 0));
}

namespace {
struct UnreadableFDKey {
    uint8_t loc;
    uint8_t sc;
    FailureDomain fd;

    bool operator==(const UnreadableFDKey& other) const {
        return loc == other.loc && sc == other.sc && fd == other.fd;
    }
};

struct UnreadableFDKeyHash {
    __attribute__((no_sanitize("integer"))) // FNV-1a wraps by design
    std::size_t operator()(const UnreadableFDKey& k) const {
        size_t hash = 2166136261u;
        hash = (hash ^ k.loc) * 16777619u;
        hash = (hash ^ k.sc) * 16777619u;
        for (uint8_t b : k.fd.name.data) {
            hash = (hash ^ b) * 16777619u;
        }
        return hash;
    }
};
}

std::vector<UnreadableFailureDomains> unreadableFailureDomains(const std::vector<FullBlockServiceInfo>& blockServices) {
    std::vector<UnreadableFailureDomains> stats;
    std::unordered_set<UnreadableFDKey, UnreadableFDKeyHash> unreadableFDs;

    for (const auto& bs : blockServices) {
        if(!bs.hasFiles || blockServiceFlagsReadable(bs.flags)) {
            continue;
        }

        auto it = std::find_if(stats.begin(), stats.end(), [&](const UnreadableFailureDomains& g) {
            return g.locationId == bs.locationId && g.storageClass == bs.storageClass;
        });
        if (it == stats.end()) {
            stats.push_back({bs.locationId, bs.storageClass, 1});
            unreadableFDs.insert({bs.locationId, bs.storageClass, bs.failureDomain});
        } else {
            if (unreadableFDs.find({bs.locationId, bs.storageClass, bs.failureDomain}) == unreadableFDs.end()) {
                unreadableFDs.insert({bs.locationId, bs.storageClass, bs.failureDomain});
                it->count++;
            }
        }
    }
    return stats;
}

void RegistryDB::blockServices(std::vector<FullBlockServiceInfo>& out) const{
    out.clear();
    auto *it = _db->NewIterator(rocksdb::ReadOptions(), _blockServicesCf);
    for (it->SeekToFirst(); it->Valid(); it->Next()) {
        readBlockServiceInfo(it->key(), it->value(), out.emplace_back());
    }
    ROCKS_DB_CHECKED(it->status());
    delete it;
}
