// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

#include <algorithm>
#include <array>
#include <filesystem>
#include <map>
#include <vector>

// Exercise the server and writer loops without running the registry or reader threads.
#include "../shard/Shard.cpp"

#define DOCTEST_CONFIG_IMPLEMENT_WITH_MAIN
#include "doctest.h"

struct ProxyTestDir {
    std::string path = "temp-shard-proxy.XXXXXX";

    ProxyTestDir() {
        if (mkdtemp(path.data()) == nullptr) {
            throw SYSCALL_EXCEPTION("mkdtemp");
        }
    }

    ~ProxyTestDir() {
        std::error_code ec;
        std::filesystem::remove_all(path, ec);
    }
};

static AddrsInfo loopback() {
    AddrsInfo addrs;
    addrs[0].ip = Ip({127, 0, 0, 1});
    return addrs;
}

// A proxy-location shard leader (location 1) whose primary leader and client are plain sockets.
struct ProxyHarness {
    ProxyTestDir dir;
    Logger logger{LogLevel::LOG_ERROR, STDERR_FILENO, false, false};
    std::shared_ptr<XmonAgent> xmon;
    Env env{logger, xmon, "proxy_test"};
    ShardOptions options;
    std::unique_ptr<SharedRocksDB> db;
    std::unique_ptr<BlockServicesCacheDB> cache;
    std::unique_ptr<ShardDB> shardDB;
    std::unique_ptr<LogsDB> logsDB;
    std::unique_ptr<ShardShared> shared;
    std::array<UDPSocketPair, 1> client{UDPSocketPair(env, loopback())};
    std::array<UDPSocketPair, 1> primary{UDPSocketPair(env, loopback())};
    std::unique_ptr<ShardServer> server;
    std::unique_ptr<ShardWriter> writer;
    UDPSender sender;
    UDPReceiver<1> receiver;
    AES128Key expandedShardKey;

    ProxyHarness() {
        options.shardId = 0;
        options.logsDBOptions.dbDir = dir.path;
        options.logsDBOptions.replicaId = 0;
        options.logsDBOptions.location = 1;
        options.logsDBOptions.avoidBeingLeader = false;
        options.logsDBOptions.noReplication = true;
        options.heartbeatEmissionInterval = 0;

        db = std::make_unique<SharedRocksDB>(logger, xmon, dir.path + "/db", dir.path + "/statistics");
        db->registerCFDescriptors(ShardDB::getColumnFamilyDescriptors());
        db->registerCFDescriptors(LogsDB::getColumnFamilyDescriptors());
        db->registerCFDescriptors(BlockServicesCacheDB::getColumnFamilyDescriptors());
        rocksdb::Options dbOptions;
        dbOptions.create_if_missing = true;
        dbOptions.create_missing_column_families = true;
        dbOptions.manual_wal_flush = true;
        db->open(dbOptions);
        cache = std::make_unique<BlockServicesCacheDB>(logger, xmon, *db, 0_sec, 0, 0, 0);
        shardDB = std::make_unique<ShardDB>(logger, xmon, options.shardId, options.logsDBOptions.location, DEFAULT_DEADLINE_INTERVAL, *db, *cache);
        logsDB = std::make_unique<LogsDB>(logger, xmon, *db, 0, shardDB->lastAppliedLogEntry(), true, false, false);

        shared = std::make_unique<ShardShared>(options, *db, *cache, *shardDB, *logsDB, UDPSocketPair(env, loopback()), logger, xmon);
        shared->isInitiated = true;
        shared->isBlockServiceCacheInitiated = true;
        std::vector<FullShardInfo> leaders;
        leaders.emplace_back(ShardReplicaId(ShardId(0), ReplicaId(0)), true, primary[0].addr(), ternNow(), 0);
        shared->setLeadersAtOtherLocations(std::move(leaders));
        server = std::make_unique<ShardServer>(logger, xmon, *shared);
        writer = std::make_unique<ShardWriter>(logger, xmon, *shared);
        expandKey(ShardKey, expandedShardKey);

        writer->step();
        REQUIRE(logsDB->isLeader());
    }

    void step() {
        server->step();
        writer->step();
    }

    void sendSetTimes(const std::vector<uint64_t>& ids) {
        for (uint64_t id : ids) {
            ShardReqMsg req;
            req.id = id;
            auto& setTime = req.body.setSetTime();
            setTime.id = inodeFor(id);
            setTime.atime = (1ull << 63) | 1234;
            sender.prepareOutgoingMessage(env, client[0].addr(), 0, shared->sock().addr()[0],
                [&](BincodeBuf& buf) { req.pack(buf); });
        }
        sender.sendMessages(env, client[0]);
        step();
    }

    static InodeId inodeFor(uint64_t clientReqId) {
        return InodeId(InodeType::DIRECTORY, ShardId(0), 1000 + clientReqId);
    }

    // Client request id -> proxy request id of what the shard forwarded to the primary.
    std::map<uint64_t, uint64_t> receiveForwarded(const std::vector<uint64_t>& clientReqIds) {
        REQUIRE(receiver.receiveMessages(env, primary, -1, 1_sec));
        auto& msgs = receiver.messages()[0];
        REQUIRE(msgs.size() == clientReqIds.size());
        std::map<uint64_t, uint64_t> proxyIds;
        for (auto& msg : msgs) {
            ProxyShardReqMsg req;
            req.unpack(msg.buf, expandedShardKey);
            for (uint64_t clientReqId : clientReqIds) {
                if (req.body.getSetTime().id == inodeFor(clientReqId)) {
                    proxyIds[clientReqId] = req.id;
                }
            }
        }
        REQUIRE(proxyIds.size() == clientReqIds.size());
        return proxyIds;
    }

    void prepareErrorResponse(uint64_t proxyReqId, uint64_t checkpoint) {
        ProxyShardRespMsg resp;
        resp.id = proxyReqId;
        resp.body.checkPointIdx = LogIdx(checkpoint);
        resp.body.resp.setError() = TernError::TYPE_IS_DIRECTORY;
        sender.prepareOutgoingMessage(env, primary[0].addr(), 0, shared->sock().addr()[0],
            [&](BincodeBuf& buf) { resp.pack(buf, expandedShardKey); });
    }

    // Replicate heartbeat entries 1..lastIdx from the primary, all released.
    void replicateHeartbeats(uint64_t lastIdx) {
        for (uint64_t idx = 1; idx <= lastIdx; ++idx) {
            ShardLogEntry entry;
            entry.time = ternNow();
            entry.idx = LogIdx(idx);
            entry.body.setHeartbeat();
            std::array<uint8_t, MAX_UDP_MTU> data;
            BincodeBuf entryBuf((char*)data.data(), data.size());
            entry.pack(entryBuf);
            LogReqMsg logWrite;
            logWrite.id = 0;
            auto& write = logWrite.body.setLogWrite();
            write.idx = LogIdx(idx);
            write.value.els.assign(entryBuf.data, entryBuf.cursor);
            write.lastReleased = LogIdx(lastIdx);
            sender.prepareOutgoingMessage(env, primary[0].addr(), 0, shared->sock().addr()[0],
                [&](BincodeBuf& buf) { logWrite.pack(buf, expandedShardKey); });
        }
        sender.sendMessages(env, primary[0]);
        step();
        writer->step();
    }

    // Ids of the error responses the client received, sorted.
    std::vector<uint64_t> receiveClientErrorIds(Duration timeout) {
        REQUIRE(receiver.receiveMessages(env, client, -1, timeout));
        std::vector<uint64_t> ids;
        for (auto& msg : receiver.messages()[0]) {
            ShardRespMsg resp;
            resp.unpack(msg.buf);
            REQUIRE(resp.body.kind() == ShardMessageKind::ERROR);
            CHECK(resp.body.getError() == TernError::TYPE_IS_DIRECTORY);
            ids.emplace_back(resp.id);
        }
        std::sort(ids.begin(), ids.end());
        return ids;
    }
};

TEST_CASE("Proxy releases every response at or below the applied checkpoint") {
    ProxyHarness h;
    h.sendSetTimes({100, 101, 102});
    auto forwarded = h.receiveForwarded({100, 101, 102});
    // Two responses share checkpoint 1 (as prepare errors do); one waits on checkpoint 2.
    h.prepareErrorResponse(forwarded.at(100), 1);
    h.prepareErrorResponse(forwarded.at(101), 1);
    h.prepareErrorResponse(forwarded.at(102), 2);
    h.sender.sendMessages(h.env, h.primary[0]);
    h.step();

    h.replicateHeartbeats(2);

    CHECK(h.receiveClientErrorIds(1_sec) == std::vector<uint64_t>{100, 101, 102});
}

TEST_CASE("Proxy does not park responses to fire-and-forget requests") {
    ProxyHarness h;
    h.sendSetTimes({0, 100});
    auto forwarded = h.receiveForwarded({0, 100});
    // Both checkpoints are ahead of the proxy, so a response would normally be parked.
    h.prepareErrorResponse(forwarded.at(0), 2);
    h.prepareErrorResponse(forwarded.at(100), 2);
    h.sender.sendMessages(h.env, h.primary[0]);
    h.step();

    h.replicateHeartbeats(2);

    CHECK(h.receiveClientErrorIds(1_sec) == std::vector<uint64_t>{100});
    CHECK(h.receiveClientErrorIds(100_ms).empty());
}
