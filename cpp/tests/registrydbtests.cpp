// Copyright 2025 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

#include <algorithm>
#include <functional>
#include <iostream>
#include <ostream>
#include <resolv.h>

#include "Bincode.hpp"
#include "Msgs.hpp"
#include "MsgsGen.hpp"
#include "RegistryMetrics.hpp"
#include "Time.hpp"
#include "utils/TempRegistryDB.hpp"

#define DOCTEST_CONFIG_IMPLEMENT_WITH_MAIN
#include "doctest.h"

REGISTER_EXCEPTION_TRANSLATOR(AbstractException& ex) {
    std::stringstream ss;
    ss << std::endl << ex.what() << std::endl;
    return doctest::String(ss.str().c_str());
}

TEST_CASE("CreateReopen") {
    RegistryOptions options;
    TempRegistryDB db(LogLevel::LOG_ERROR);

    db.open(options);
    db.close();
    db.open(options);
}

TEST_CASE("Initialization") {
    RegistryOptions options;
    TempRegistryDB db(LogLevel::LOG_ERROR);

    db.open(options);

    std::vector<LocationInfo> locations;
    db->locations(locations);
    REQUIRE(locations.size() == 1);
    CHECK(locations[0].id == DEFAULT_LOCATION);
    CHECK(locations[0].name == "default");

    std::vector<FullRegistryInfo> registries;
    db->registries(registries);
    CHECK(registries.size() == LogsDB::REPLICA_COUNT);

    std::vector<FullShardInfo> shards;
    db->shards(shards);
    CHECK(!shards.empty());
    CHECK(shards.size() == LogsDB::REPLICA_COUNT * ShardId::SHARD_COUNT);

    std::vector<CdcInfo> cdcs;
    db->cdcs(cdcs);
    CHECK(!cdcs.empty());
    CHECK(cdcs.size() == LogsDB::REPLICA_COUNT);
}

TEST_CASE("CreateLocation") {
    RegistryOptions options;
    TempRegistryDB db(LogLevel::LOG_ERROR);
    db.open(options);

    std::vector<LogsDBLogEntry> logEntries;
    std::vector<RegistryDBWriteResult> writeResults;

    auto& entry = logEntries.emplace_back();
    entry.idx = db->lastAppliedLogEntry() + 1;
    RegistryDBLogEntry registryLogEntry;
    registryLogEntry.entryTime = ternNow();
    auto& reqContainer = registryLogEntry.requests.els.emplace_back();
    auto& createReq = reqContainer.setCreateLocation();
    createReq.id = DEFAULT_LOCATION;
    createReq.name = "test-location";

    SUBCASE("failureOnExists") {
        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::LOCATION_EXISTS);
        CHECK(writeResults[0].kind == RegistryMessageKind::CREATE_LOCATION);
    }

    SUBCASE("createSucceeded") {
        createReq.id = LocationId(42);
        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::NO_ERROR);
        CHECK(writeResults[0].kind == RegistryMessageKind::CREATE_LOCATION);

        std::vector<LocationInfo> locations;
        db->locations(locations);
        REQUIRE(locations.size() == 2);

        bool found = false;
        for (const auto& loc : locations) {
            if (loc.id == LocationId(42)) {
                CHECK(loc.name == "test-location");
                found = true;
                break;
            }
        }
        CHECK(found);
        std::vector<FullRegistryInfo> registries;
        db->registries(registries);
        CHECK(registries.size() == LogsDB::REPLICA_COUNT);

        std::vector<FullShardInfo> shards;
        db->shards(shards);
        CHECK(!shards.empty());
        CHECK(shards.size() == LogsDB::REPLICA_COUNT * ShardId::SHARD_COUNT * locations.size());

        std::vector<CdcInfo> cdcs;
        db->cdcs(cdcs);
        CHECK(!cdcs.empty());
        CHECK(cdcs.size() == LogsDB::REPLICA_COUNT * locations.size());
    }
}

TEST_CASE("RenameLocation") {
    RegistryOptions options;
    TempRegistryDB db(LogLevel::LOG_ERROR);
    db.open(options);

    std::vector<LogsDBLogEntry> logEntries;
    std::vector<RegistryDBWriteResult> writeResults;

    auto& entry = logEntries.emplace_back();
    entry.idx = db->lastAppliedLogEntry() + 1;

    RegistryDBLogEntry registryLogEntry;
    registryLogEntry.entryTime = ternNow();
    auto& reqContainer = registryLogEntry.requests.els.emplace_back();
    auto& renameReq = reqContainer.setRenameLocation();
    renameReq.id = LocationId(10);
    renameReq.name = "new-name";
    SUBCASE("failNotFound") {
        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == logEntries.size());
        CHECK(writeResults[0].err == TernError::LOCATION_NOT_FOUND);
        CHECK(writeResults[0].kind == RegistryMessageKind::RENAME_LOCATION);
    }

    SUBCASE("renameSucceeded") {
        renameReq.id = DEFAULT_LOCATION;
        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == logEntries.size());
        CHECK(writeResults[0].err == TernError::NO_ERROR);
        CHECK(writeResults[0].kind == RegistryMessageKind::RENAME_LOCATION);
        std::vector<LocationInfo> locations;
        db->locations(locations);

        bool found = false;
        for (const auto& loc : locations) {
            if (loc.id == LocationId(DEFAULT_LOCATION)) {
                CHECK(loc.name == "new-name");
                found = true;
                break;
            }
        }
        CHECK(found);
    }
}

TEST_CASE("RegisterShard") {
    RegistryOptions options;
    TempRegistryDB db(LogLevel::LOG_ERROR);
    db.open(options);

    std::vector<LogsDBLogEntry> logEntries;
    std::vector<RegistryDBWriteResult> writeResults;
    AddrsInfo addrsInfo;
    parseIpv4Addr("1.2.3.4:8080",addrsInfo.addrs[0]);
    parseIpv4Addr("5.6.7.8:8081",addrsInfo.addrs[1]);
    auto& entry = logEntries.emplace_back();
    entry.idx = db->lastAppliedLogEntry() + 1;

    RegistryDBLogEntry registryLogEntry;
    registryLogEntry.entryTime = ternNow();
    auto& reqContainer = registryLogEntry.requests.els.emplace_back();
    auto& registerReq = reqContainer.setRegisterShard();
    registerReq.location = LocationId(10);
    registerReq.shrid = ShardReplicaId(ShardId(1), ReplicaId(0));
    registerReq.isLeader = true;
    registerReq.addrs = addrsInfo;
    SUBCASE("failInvalidReplica") {
        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::INVALID_REPLICA);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_SHARD);
    }
    SUBCASE("registerNew") {
        registerReq.location = DEFAULT_LOCATION;
        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::NO_ERROR);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_SHARD);

        std::vector<FullShardInfo> shards;
        db->shards(shards);

        bool found = false;
        for (const auto& shard : shards) {
            if (shard.locationId == LocationId(DEFAULT_LOCATION) &&
                shard.id.replicaId() == ReplicaId(0) &&
                shard.id.shardId() == ShardId(1)) {
                CHECK(shard.isLeader == true);
                CHECK(shard.addrs == addrsInfo);
                found = true;
                break;
            }
        }
        CHECK(found);
    }
    SUBCASE("updateFailLeaderPreempted") {
        registerReq.location = DEFAULT_LOCATION;
        entry.value.resize(registryLogEntry.packedSize());
        {
            BincodeBuf buf((char*)entry.value.data(), entry.value.size());
            registryLogEntry.pack(buf);
            buf.ensureFinished();
        }

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::NO_ERROR);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_SHARD);
        db.close();
        options.enforceStableLeader = true;
        db.open(options);
        registerReq.isLeader = false;
        ++entry.idx;
        {
            BincodeBuf buf((char*)entry.value.data(), entry.value.size());
            registryLogEntry.pack(buf);
            buf.ensureFinished();
        }
        writeResults.clear();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::LEADER_PREEMPTED);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_SHARD);

        db.close();
        options.enforceStableLeader = false;
        db.open(options);
        registerReq.isLeader = false;
        ++entry.idx;
        {
            BincodeBuf buf((char*)entry.value.data(), entry.value.size());
            registryLogEntry.pack(buf);
            buf.ensureFinished();
        }
        writeResults.clear();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::NO_ERROR);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_SHARD);
    }
    SUBCASE("updateFailDifferentAddressInfo") {
        registerReq.location = DEFAULT_LOCATION;
        entry.value.resize(registryLogEntry.packedSize());
        {
            BincodeBuf buf((char*)entry.value.data(), entry.value.size());
            registryLogEntry.pack(buf);
            buf.ensureFinished();
        }

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::NO_ERROR);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_SHARD);
        db.close();
        options.enforceStableIp = true;
        db.open(options);

        parseIpv4Addr("1.2.3.4:8080",registerReq.addrs.addrs[0]);
        parseIpv4Addr("5.6.7.9:8081",registerReq.addrs.addrs[1]);
        ++entry.idx;
        {
            BincodeBuf buf((char*)entry.value.data(), entry.value.size());
            registryLogEntry.pack(buf);
            buf.ensureFinished();
        }
        writeResults.clear();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::NO_ERROR);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_SHARD);

        registerReq.addrs.addrs[0].clear();
        ++entry.idx;
        {
            BincodeBuf buf((char*)entry.value.data(), entry.value.size());
            registryLogEntry.pack(buf);
            buf.ensureFinished();
        }
        writeResults.clear();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::NO_ERROR);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_SHARD);

        parseIpv4Addr("5.4.3.2:8080",registerReq.addrs.addrs[0]);
        parseIpv4Addr("9.8.7.6:8081",registerReq.addrs.addrs[1]);
        ++entry.idx;
        {
            BincodeBuf buf((char*)entry.value.data(), entry.value.size());
            registryLogEntry.pack(buf);
            buf.ensureFinished();
        }
        writeResults.clear();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::DIFFERENT_ADDRS_INFO);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_SHARD);

        db.close();
        options.enforceStableIp = false;
        db.open(options);
        registerReq.isLeader = false;
        ++entry.idx;
        {
            BincodeBuf buf((char*)entry.value.data(), entry.value.size());
            registryLogEntry.pack(buf);
            buf.ensureFinished();
        }
        writeResults.clear();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::NO_ERROR);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_SHARD);
    }
}

TEST_CASE("RegisterCDC") {
    RegistryOptions options;
    TempRegistryDB db(LogLevel::LOG_ERROR);
    db.open(options);

    std::vector<LogsDBLogEntry> logEntries;
    std::vector<RegistryDBWriteResult> writeResults;
    AddrsInfo addrsInfo;
    parseIpv4Addr("1.2.3.4:8080",addrsInfo.addrs[0]);
    parseIpv4Addr("5.6.7.8:8081",addrsInfo.addrs[1]);
    auto& entry = logEntries.emplace_back();
    entry.idx = db->lastAppliedLogEntry() + 1;

    RegistryDBLogEntry registryLogEntry;
    registryLogEntry.entryTime = ternNow();
    auto& reqContainer = registryLogEntry.requests.els.emplace_back();
    auto& registerReq = reqContainer.setRegisterCdc();
    registerReq.location = LocationId(10);
    registerReq.replica = ReplicaId(0);
    registerReq.isLeader = true;
    registerReq.addrs = addrsInfo;
    SUBCASE("failInvalidReplica") {
        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::INVALID_REPLICA);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_CDC);
    }
    SUBCASE("registerNew") {
        registerReq.location = DEFAULT_LOCATION;
        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::NO_ERROR);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_CDC);

        std::vector<CdcInfo> cdcs;
        db->cdcs(cdcs);

        bool found = false;
        for (const auto& cdc : cdcs) {
            if (cdc.locationId == LocationId(DEFAULT_LOCATION) &&
                cdc.replicaId == ReplicaId(0)) {
                CHECK(cdc.isLeader == true);
                CHECK(cdc.addrs == addrsInfo);
                found = true;
                break;
            }
        }
        CHECK(found);
    }
    SUBCASE("updateFailLeaderPreempted") {
        registerReq.location = DEFAULT_LOCATION;
        entry.value.resize(registryLogEntry.packedSize());
        {
            BincodeBuf buf((char*)entry.value.data(), entry.value.size());
            registryLogEntry.pack(buf);
            buf.ensureFinished();
        }

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::NO_ERROR);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_CDC);
        db.close();
        options.enforceStableLeader = true;
        db.open(options);
        registerReq.isLeader = false;
        ++entry.idx;
        {
            BincodeBuf buf((char*)entry.value.data(), entry.value.size());
            registryLogEntry.pack(buf);
            buf.ensureFinished();
        }
        writeResults.clear();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::LEADER_PREEMPTED);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_CDC);

        db.close();
        options.enforceStableLeader = false;
        db.open(options);
        registerReq.isLeader = false;
        ++entry.idx;
        {
            BincodeBuf buf((char*)entry.value.data(), entry.value.size());
            registryLogEntry.pack(buf);
            buf.ensureFinished();
        }
        writeResults.clear();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::NO_ERROR);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_CDC);
    }
    SUBCASE("updateFailDifferentAddressInfo") {
        registerReq.location = DEFAULT_LOCATION;
        entry.value.resize(registryLogEntry.packedSize());
        {
            BincodeBuf buf((char*)entry.value.data(), entry.value.size());
            registryLogEntry.pack(buf);
            buf.ensureFinished();
        }

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::NO_ERROR);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_CDC);
        db.close();
        options.enforceStableIp = true;
        db.open(options);

        parseIpv4Addr("1.2.3.4:8080",registerReq.addrs.addrs[0]);
        parseIpv4Addr("5.6.7.9:8081",registerReq.addrs.addrs[1]);
        ++entry.idx;
        {
            BincodeBuf buf((char*)entry.value.data(), entry.value.size());
            registryLogEntry.pack(buf);
            buf.ensureFinished();
        }
        writeResults.clear();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::NO_ERROR);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_CDC);

        registerReq.addrs.addrs[0].clear();
        ++entry.idx;
        {
            BincodeBuf buf((char*)entry.value.data(), entry.value.size());
            registryLogEntry.pack(buf);
            buf.ensureFinished();
        }
        writeResults.clear();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::NO_ERROR);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_CDC);

        parseIpv4Addr("5.4.3.2:8080",registerReq.addrs.addrs[0]);
        parseIpv4Addr("9.8.7.6:8081",registerReq.addrs.addrs[1]);
        ++entry.idx;
        {
            BincodeBuf buf((char*)entry.value.data(), entry.value.size());
            registryLogEntry.pack(buf);
            buf.ensureFinished();
        }
        writeResults.clear();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::DIFFERENT_ADDRS_INFO);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_CDC);

        db.close();
        options.enforceStableIp = false;
        db.open(options);
        registerReq.isLeader = false;
        ++entry.idx;
        {
            BincodeBuf buf((char*)entry.value.data(), entry.value.size());
            registryLogEntry.pack(buf);
            buf.ensureFinished();
        }
        writeResults.clear();

        db->processLogEntries(logEntries, writeResults);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::NO_ERROR);
        CHECK(writeResults[0].kind == RegistryMessageKind::REGISTER_CDC);
    }
}

TEST_CASE("RegisterBlockServices") {
    RegistryOptions options;
    TempRegistryDB db(LogLevel::LOG_ERROR);
    db.open(options);

    std::vector<LogsDBLogEntry> logEntries;
    std::vector<RegistryDBWriteResult> writeResults;

    RegisterBlockServiceInfo info;
    auto now = ternNow();
    {
        auto& entry = logEntries.emplace_back();
        entry.idx = db->lastAppliedLogEntry() + 1;

        RegistryDBLogEntry registryLogEntry;
        registryLogEntry.entryTime = now;
        auto& reqContainer = registryLogEntry.requests.els.emplace_back();
        auto& registerReq = reqContainer.setRegisterBlockServices();
        info.id = BlockServiceId(100);
        info.locationId = DEFAULT_LOCATION;
        info.storageClass = 1;
        info.failureDomain.name = "test-fd";
        info.secretKey = "test-secret-key";
        info.capacityBytes = 1000000;
        info.availableBytes = 500000;
        info.blocks = 100;
        info.path = "/test/path";

        parseIpv4Addr("1.2.3.4:8080",info.addrs.addrs[0]);
        parseIpv4Addr("5.6.7.8:8081",info.addrs.addrs[1]);

        registerReq.blockServices.els.emplace_back(info);

        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();
    }

    db->processLogEntries(logEntries, writeResults);

    REQUIRE(writeResults.size() == 1);
    CHECK(writeResults[0].err == TernError::NO_ERROR);

    auto heartbeat = [&](TernTime heartbeatTime) {
        logEntries.clear();
        writeResults.clear();

        auto& entry = logEntries.emplace_back();
        entry.idx = db->lastAppliedLogEntry() + 1;
        RegistryDBLogEntry registryLogEntry;
        registryLogEntry.entryTime = heartbeatTime;
        registryLogEntry.requests.els.emplace_back().setRegisterBlockServices().blockServices.els.emplace_back(info);

        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();

        db->processLogEntries(logEntries, writeResults);
    };

    SUBCASE("registerNew") {
        std::vector<FullBlockServiceInfo> services;
        db->blockServices(services);

        REQUIRE(services.size() >= 1);
        bool found = false;
        for (const auto& service : services) {
            if (service.id == info.id) {
                CHECK(service.locationId == info.locationId);
                CHECK(service.storageClass == info.storageClass);
                CHECK(service.capacityBytes == info.capacityBytes);
                CHECK(service.availableBytes == info.availableBytes);
                CHECK(service.blocks == info.blocks);
                CHECK(service.path == info.path);
                CHECK(service.lastInfoChange == now);
                CHECK(service.lastSeen == now);
                CHECK(service.firstSeen == now);
                CHECK(service.secretKey == info.secretKey);
                CHECK(service.flags == info.flags);
                found = true;
                break;
            }
        }
        CHECK(found);
    }

    SUBCASE("updatePathOnHeartbeat") {
        auto heartbeatTime = now + 1_sec;
        info.path = "/test/new-path";
        heartbeat(heartbeatTime);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::NO_ERROR);

        std::vector<FullBlockServiceInfo> services;
        db->blockServices(services);
        auto service = std::find_if(services.begin(), services.end(),
            [&](const FullBlockServiceInfo& candidate) { return candidate.id == info.id; });
        REQUIRE(service != services.end());
        CHECK(service->path == info.path);
        CHECK(service->lastInfoChange == heartbeatTime);
    }

    SUBCASE("rejectPathChangeWhenStablePathEnforced") {
        db.close();
        options.enforceStableBlockServicePath = true;
        db.open(options);

        info.path = "/test/new-path";
        heartbeat(now + 1_sec);

        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::INCONSISTENT_BLOCK_SERVICE_REGISTRATION);

        std::vector<FullBlockServiceInfo> services;
        db->blockServices(services);
        auto service = std::find_if(services.begin(), services.end(),
            [&](const FullBlockServiceInfo& candidate) { return candidate.id == info.id; });
        REQUIRE(service != services.end());
        CHECK(service->path == "/test/path");
        CHECK(service->lastInfoChange == now);
    }
}

TEST_CASE("BlockServiceStaleness") {
    RegistryOptions options;
    TempRegistryDB db(LogLevel::LOG_ERROR);
    db.open(options);

    auto heartbeat = [&](uint64_t id, TernTime at) {
        std::vector<LogsDBLogEntry> logEntries;
        std::vector<RegistryDBWriteResult> writeResults;
        auto& entry = logEntries.emplace_back();
        entry.idx = db->lastAppliedLogEntry() + 1;
        RegistryDBLogEntry registryLogEntry;
        registryLogEntry.entryTime = at;
        RegisterBlockServiceInfo info;
        info.id = BlockServiceId(id);
        info.locationId = DEFAULT_LOCATION;
        info.storageClass = 1;
        info.failureDomain.name = "test-fd";
        info.secretKey = "test-secret-key";
        info.capacityBytes = 1000000;
        info.availableBytes = 500000;
        info.path = "/test/path";
        parseIpv4Addr("1.2.3.4:8080", info.addrs.addrs[0]);
        registryLogEntry.requests.els.emplace_back().setRegisterBlockServices().blockServices.els.emplace_back(info);
        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();
        db->processLogEntries(logEntries, writeResults);
        REQUIRE(writeResults.size() == 1);
        CHECK(writeResults[0].err == TernError::NO_ERROR);
    };
    auto isStale = [&](uint64_t id) {
        std::vector<FullBlockServiceInfo> services;
        db->blockServices(services);
        auto service = std::find_if(services.begin(), services.end(),
            [&](const FullBlockServiceInfo& candidate) { return candidate.id.u64 == id; });
        REQUIRE(service != services.end());
        return (service->flags & BlockServiceFlags::STALE) != BlockServiceFlags::EMPTY;
    };

    auto t0 = ternNow();
    auto delay = options.staleDelay;
    heartbeat(1, t0);
    heartbeat(2, t0 + 1_sec);

    SUBCASE("staleAfterDelayOnly") {
        // 3 keeps heartbeating and moves time forward, refreshed keys leave tombstones behind
        for (int i = 2; i < 100; i++) {
            heartbeat(3, t0 + Duration(i * (1_sec).ns));
            CHECK(!isStale(1));
        }
        heartbeat(3, t0 + delay - Duration(1));
        CHECK(!isStale(1));
        heartbeat(3, t0 + delay);
        CHECK(isStale(1));
        CHECK(!isStale(2));
        heartbeat(3, t0 + delay + 1_sec);
        CHECK(isStale(2));
        CHECK(!isStale(3));
        // back from the dead and stale again
        heartbeat(1, t0 + delay + 2_sec);
        CHECK(!isStale(1));
        heartbeat(3, t0 + delay + delay + 2_sec);
        CHECK(isStale(1));
    }

    SUBCASE("heartbeatInThePast") {
        auto t1 = t0 + delay + delay;
        heartbeat(3, t1);
        CHECK(isStale(1));
        CHECK(isStale(2));
        // clock went back, 4 lands below where we already scanned
        heartbeat(4, t0 + 2_sec);
        CHECK(!isStale(4));
        heartbeat(3, t1 + 1_sec);
        CHECK(isStale(4));
        CHECK(!isStale(3));
    }

    SUBCASE("reopen") {
        heartbeat(3, t0 + delay - Duration(1));
        CHECK(!isStale(1));
        db.close();
        db.open(options);
        heartbeat(3, t0 + delay);
        CHECK(isStale(1));
        CHECK(!isStale(2));
    }
}

TEST_CASE("ShardBlockServices") {
    RegistryOptions options;
    TempRegistryDB db(LogLevel::LOG_ERROR);
    db.open(options);

    std::vector<LogsDBLogEntry> logEntries;
    std::vector<RegistryDBWriteResult> writeResults;

    {
        auto& entry = logEntries.emplace_back();
        entry.idx = db->lastAppliedLogEntry() + 1;

        RegistryDBLogEntry registryLogEntry;
        registryLogEntry.entryTime = ternNow();
        auto& reqContainer = registryLogEntry.requests.els.emplace_back();
        auto& registerReq = reqContainer.setRegisterBlockServices();

        auto& service = registerReq.blockServices.els.emplace_back();
        service.id = BlockServiceId(200);
        service.locationId = DEFAULT_LOCATION;
        service.storageClass = 1;
        service.failureDomain.name = "test-fd";
        service.secretKey = "test-key";
        service.capacityBytes = 1000000;
        service.availableBytes = 500000;
        service.blocks = 100;
        service.path = "/test/path";

        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();
    }

    db->processLogEntries(logEntries, writeResults);

    REQUIRE(writeResults.size() == 1);
    CHECK(writeResults[0].err == TernError::NO_ERROR);


    std::vector<BlockServiceInfoShort> shardServices;
    db->shardBlockServices(ShardId(0), shardServices);

    CHECK(!shardServices.empty());

    bool found = false;
    for (const auto& service : shardServices) {
        if (service.id == 200) {
            CHECK(service.locationId == DEFAULT_LOCATION);
            CHECK(service.storageClass == 1);
            found = true;
            break;
        }
    }
    CHECK(found);
}

TEST_CASE("DecommissionBlockService") {
    RegistryOptions options;
    TempRegistryDB db(LogLevel::LOG_ERROR);
    db.open(options);

    std::vector<LogsDBLogEntry> logEntries;
    std::vector<RegistryDBWriteResult> writeResults;

    auto now = ternNow();
    SUBCASE("recent") {}
    SUBCASE("emptyAndOlderThanOneWeek") {
        now = now - 336_hours;
    }

    {
        auto& entry = logEntries.emplace_back();
        entry.idx = db->lastAppliedLogEntry() + 1;

        RegistryDBLogEntry registryLogEntry;
        registryLogEntry.entryTime = now;
        auto& reqContainer = registryLogEntry.requests.els.emplace_back();
        auto& registerReq = reqContainer.setRegisterBlockServices();

        auto& service = registerReq.blockServices.els.emplace_back();
        service.id = BlockServiceId(300);
        service.locationId = DEFAULT_LOCATION;
        service.storageClass = 1;

        service.failureDomain.name = "test-fd";
        service.secretKey = "test-key";
        service.capacityBytes = 1000000;
        service.availableBytes = 500000;
        service.blocks = 100;
        service.path = "/test/path";

        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();
    }

    {
        auto& entry = logEntries.emplace_back();
        entry.idx = db->lastAppliedLogEntry() + 2;

        RegistryDBLogEntry registryLogEntry;
        registryLogEntry.entryTime = now;
        auto& reqContainer = registryLogEntry.requests.els.emplace_back();
        auto& decommissionReq = reqContainer.setDecommissionBlockService();
        decommissionReq.id = BlockServiceId(300);

        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();
    }

    db->processLogEntries(logEntries, writeResults);

    REQUIRE(writeResults.size() == 2);
    CHECK(writeResults[0].err == TernError::NO_ERROR);
    CHECK(writeResults[1].err == TernError::NO_ERROR);

    std::vector<FullBlockServiceInfo> services;
    db->blockServices(services);

    bool found = false;
    for (const auto& service : services) {
        if (service.id == BlockServiceId(300)) {
            CHECK(service.flags == BlockServiceFlags::DECOMMISSIONED);
            CHECK_FALSE(service.hasFiles);
            CHECK(service.lastInfoChange == now);
            found = true;
            break;
        }
    }
    CHECK(found);
}

TEST_CASE("ShardBlockServiceAssignment") {
    RegistryOptions options;
    options.blockServiceUsageDelay = 0_mins;  // Ensure immediate availability
    options.maxFailureDomainsPerShard = 50; // Increase limit for testing
    TempRegistryDB db(LogLevel::LOG_ERROR);
    db.open(options);

    std::vector<LogsDBLogEntry> logEntries;
    std::vector<RegistryDBWriteResult> writeResults;

    SUBCASE("Simple_15FDs_3ServicesEach") {
        // Create 15 failure domains with 3 services each (minimum is 14 FDs)
        auto baseIdx = db->lastAppliedLogEntry();
        for (int fdIdx = 0; fdIdx < 15; ++fdIdx) {
            auto& entry = logEntries.emplace_back();
            entry.idx = baseIdx + fdIdx + 1;

            RegistryDBLogEntry registryLogEntry;
            registryLogEntry.entryTime = ternNow();
            auto& reqContainer = registryLogEntry.requests.els.emplace_back();
            auto& registerReq = reqContainer.setRegisterBlockServices();

            for (int serviceIdx = 0; serviceIdx < 3; ++serviceIdx) {
                auto& service = registerReq.blockServices.els.emplace_back();
                service.id = BlockServiceId(100 + fdIdx * 3 + serviceIdx);
                service.locationId = DEFAULT_LOCATION;
                service.storageClass = 1;
                std::string fdName = "fd-" + std::to_string(fdIdx);
                service.failureDomain.name.copy(fdName.c_str(), fdName.size());
                service.secretKey = "test-key";
                service.capacityBytes = 2000000000000ULL;
                service.availableBytes = 1000000000000ULL;
                service.blocks = 1000;
                service.path = "/test/path";
            }

            entry.value.resize(registryLogEntry.packedSize());
            BincodeBuf buf((char*)entry.value.data(), entry.value.size());
            registryLogEntry.pack(buf);
            buf.ensureFinished();
        }

        db->processLogEntries(logEntries, writeResults);
        REQUIRE(writeResults.size() == logEntries.size());

        // First verify that block services were actually written
        std::vector<FullBlockServiceInfo> allServices;
        db->blockServices(allServices);
        int writtenCount = 0;
        int writableCount = 0;
        for (const auto& svc : allServices) {
            if (svc.id.u64 >= 100 && svc.id.u64 < 145) {
                writtenCount++;
                CHECK(svc.availableBytes > 0);
                CHECK(svc.storageClass == 1);
                // Check if service would be considered writable
                if (blockServiceFlagsWritable(svc.flags) && svc.availableBytes > 0) {
                    writableCount++;
                }
            }
        }
        CHECK(writtenCount == 45); // 15 FDs * 3 services
        std::cout << "Written: " << writtenCount << ", Writable: " << writableCount << std::endl;

        // Check that at least one shard has some services
        int totalServices = 0;
        std::map<int, int> shardServiceCounts;
        for (int shardIdx = 0; shardIdx < 256; ++shardIdx) {
            std::vector<BlockServiceInfoShort> shardServices;
            db->shardBlockServices(ShardId(shardIdx), shardServices);
            if (shardServices.size() > 0) {
                shardServiceCounts[shardIdx] = shardServices.size();
            }
            totalServices += shardServices.size();
        }
        std::cout << "Total services across all shards: " << totalServices << std::endl;
        std::cout << "Shards with services: " << shardServiceCounts.size() << std::endl;
        CHECK(totalServices > 0);
    }

    SUBCASE("MinimumAssignment_20FDs_50ServicesEach") {
        auto baseIdx = db->lastAppliedLogEntry();
        // Create 20 failure domains with 50 services each = 1000 services
        for (int fdIdx = 0; fdIdx < 20; ++fdIdx) {
            for (int serviceIdx = 0; serviceIdx < 50; ++serviceIdx) {
                auto& entry = logEntries.emplace_back();
                entry.idx = baseIdx + logEntries.size();

                RegistryDBLogEntry registryLogEntry;
                registryLogEntry.entryTime = ternNow();
                auto& reqContainer = registryLogEntry.requests.els.emplace_back();
                auto& registerReq = reqContainer.setRegisterBlockServices();

                auto& service = registerReq.blockServices.els.emplace_back();
                service.id = BlockServiceId(1000 + fdIdx * 50 + serviceIdx);
                service.locationId = DEFAULT_LOCATION;
                service.storageClass = 1;
                std::string fdName = "fd-" + std::to_string(fdIdx);
                service.failureDomain.name.copy(fdName.c_str(), fdName.size());
                service.secretKey = "test-key";
                service.capacityBytes = 2000000000000ULL; // 2TB
                service.availableBytes = 1000000000000ULL; // 1TB
                service.blocks = 1000;
                service.path = "/test/path";

                entry.value.resize(registryLogEntry.packedSize());
                BincodeBuf buf((char*)entry.value.data(), entry.value.size());
                registryLogEntry.pack(buf);
                buf.ensureFinished();
            }
        }

        db->processLogEntries(logEntries, writeResults);
        REQUIRE(writeResults.size() == logEntries.size());

        // Verify each shard has at least 18 services
        for (int shardIdx = 0; shardIdx < 256; ++shardIdx) {
            std::vector<BlockServiceInfoShort> shardServices;
            db->shardBlockServices(ShardId(shardIdx), shardServices);
            CHECK(shardServices.size() >= 18);

            // Verify no duplicate failure domains per shard
            std::unordered_set<std::string> fds;
            for (const auto& service : shardServices) {
                std::string fdName((char*)service.failureDomain.name.data.data(),
                                   strnlen((char*)service.failureDomain.name.data.data(), 16));
                CHECK(fds.find(fdName) == fds.end());
                fds.insert(fdName);
            }
        }
    }

    SUBCASE("InsufficientFDs_10FDs") {
        auto baseIdx = db->lastAppliedLogEntry();
        // Create only 10 failure domains - can't reach 18 per shard
        for (int fdIdx = 0; fdIdx < 10; ++fdIdx) {
            for (int serviceIdx = 0; serviceIdx < 20; ++serviceIdx) {
                auto& entry = logEntries.emplace_back();
                entry.idx = baseIdx + logEntries.size();

                RegistryDBLogEntry registryLogEntry;
                registryLogEntry.entryTime = ternNow();
                auto& reqContainer = registryLogEntry.requests.els.emplace_back();
                auto& registerReq = reqContainer.setRegisterBlockServices();

                auto& service = registerReq.blockServices.els.emplace_back();
                service.id = BlockServiceId(2000 + fdIdx * 20 + serviceIdx);
                service.locationId = DEFAULT_LOCATION;
                service.storageClass = 1;
                std::string fdName = "fd-" + std::to_string(fdIdx);
                service.failureDomain.name.copy(fdName.c_str(), fdName.size());
                service.secretKey = "test-key";
                service.capacityBytes = 2000000000000ULL;
                service.availableBytes = 1000000000000ULL;
                service.blocks = 1000;
                service.path = "/test/path";

                entry.value.resize(registryLogEntry.packedSize());
                BincodeBuf buf((char*)entry.value.data(), entry.value.size());
                registryLogEntry.pack(buf);
                buf.ensureFinished();
            }
        }

        db->processLogEntries(logEntries, writeResults);
        REQUIRE(writeResults.size() == logEntries.size());

        // Each shard should have exactly 10 services (one per FD)
        for (int shardIdx = 0; shardIdx < 256; ++shardIdx) {
            std::vector<BlockServiceInfoShort> shardServices;
            db->shardBlockServices(ShardId(shardIdx), shardServices);
            CHECK(shardServices.size() == 10);
        }
    }

    SUBCASE("MixedCapacities_LowAndHighCapacity") {
        auto baseIdx = db->lastAppliedLogEntry();
        // Create 25 FDs with mixed capacities
        for (int fdIdx = 0; fdIdx < 25; ++fdIdx) {
            for (int serviceIdx = 0; serviceIdx < 10; ++serviceIdx) {
                auto& entry = logEntries.emplace_back();
                entry.idx = baseIdx + logEntries.size();

                RegistryDBLogEntry registryLogEntry;
                registryLogEntry.entryTime = ternNow();
                auto& reqContainer = registryLogEntry.requests.els.emplace_back();
                auto& registerReq = reqContainer.setRegisterBlockServices();

                auto& service = registerReq.blockServices.els.emplace_back();
                service.id = BlockServiceId(3000 + fdIdx * 10 + serviceIdx);
                service.locationId = DEFAULT_LOCATION;
                service.storageClass = 1;
                std::string fdName = "fd-" + std::to_string(fdIdx);
                service.failureDomain.name.copy(fdName.c_str(), fdName.size());
                service.secretKey = "test-key";
                service.capacityBytes = 2000000000000ULL;
                // Half low capacity (<500GB), half high capacity
                if (serviceIdx < 5) {
                    service.availableBytes = 100000000000ULL; // 100GB (low)
                } else {
                    service.availableBytes = 1000000000000ULL; // 1TB (high)
                }
                service.blocks = 1000;
                service.path = "/test/path";

                entry.value.resize(registryLogEntry.packedSize());
                BincodeBuf buf((char*)entry.value.data(), entry.value.size());
                registryLogEntry.pack(buf);
                buf.ensureFinished();
            }
        }

        db->processLogEntries(logEntries, writeResults);
        REQUIRE(writeResults.size() == logEntries.size());

        // Verify at least 18 per shard
        for (int shardIdx = 0; shardIdx < 256; ++shardIdx) {
            std::vector<BlockServiceInfoShort> shardServices;
            db->shardBlockServices(ShardId(shardIdx), shardServices);
            CHECK(shardServices.size() >= 18);
        }
    }

    SUBCASE("UnevenFDSizes") {
        auto baseIdx = db->lastAppliedLogEntry();
        // Create FDs with varying numbers of services
        int serviceId = 4000;
        for (int fdIdx = 0; fdIdx < 20; ++fdIdx) {
            int numServices = 5 + (fdIdx % 10); // 5 to 14 services per FD
            for (int serviceIdx = 0; serviceIdx < numServices; ++serviceIdx) {
                auto& entry = logEntries.emplace_back();
                entry.idx = baseIdx + logEntries.size();

                RegistryDBLogEntry registryLogEntry;
                registryLogEntry.entryTime = ternNow();
                auto& reqContainer = registryLogEntry.requests.els.emplace_back();
                auto& registerReq = reqContainer.setRegisterBlockServices();

                auto& service = registerReq.blockServices.els.emplace_back();
                service.id = BlockServiceId(serviceId++);
                service.locationId = DEFAULT_LOCATION;
                service.storageClass = 1;
                std::string fdName = "fd-" + std::to_string(fdIdx);
                service.failureDomain.name.copy(fdName.c_str(), fdName.size());
                service.secretKey = "test-key";
                service.capacityBytes = 2000000000000ULL;
                service.availableBytes = 1000000000000ULL;
                service.blocks = 1000;
                service.path = "/test/path";

                entry.value.resize(registryLogEntry.packedSize());
                BincodeBuf buf((char*)entry.value.data(), entry.value.size());
                registryLogEntry.pack(buf);
                buf.ensureFinished();
            }
        }

        db->processLogEntries(logEntries, writeResults);
        REQUIRE(writeResults.size() == logEntries.size());

        // Verify distribution
        for (int shardIdx = 0; shardIdx < 256; ++shardIdx) {
            std::vector<BlockServiceInfoShort> shardServices;
            db->shardBlockServices(ShardId(shardIdx), shardServices);
            CHECK(shardServices.size() >= 18);

            // Verify no duplicate FDs
            std::unordered_set<std::string> fds;
            for (const auto& service : shardServices) {
                std::string fdName((char*)service.failureDomain.name.data.data(),
                                   strnlen((char*)service.failureDomain.name.data.data(), 16));
                CHECK(fds.find(fdName) == fds.end());
                fds.insert(fdName);
            }
        }
    }

    SUBCASE("EvenDistribution_30FDs") {
        auto baseIdx = db->lastAppliedLogEntry();
        // Create 30 FDs with 256 services each to test even distribution
        for (int fdIdx = 0; fdIdx < 30; ++fdIdx) {
            for (int serviceIdx = 0; serviceIdx < 256; ++serviceIdx) {
                auto& entry = logEntries.emplace_back();
                entry.idx = baseIdx + logEntries.size();

                RegistryDBLogEntry registryLogEntry;
                registryLogEntry.entryTime = ternNow();
                auto& reqContainer = registryLogEntry.requests.els.emplace_back();
                auto& registerReq = reqContainer.setRegisterBlockServices();

                auto& service = registerReq.blockServices.els.emplace_back();
                service.id = BlockServiceId(5000 + fdIdx * 30 + serviceIdx);
                service.locationId = DEFAULT_LOCATION;
                service.storageClass = 1;
                std::string fdName = "fd-" + std::to_string(fdIdx);
                service.failureDomain.name.copy(fdName.c_str(), fdName.size());
                service.secretKey = "test-key";
                service.capacityBytes = 2000000000000ULL;
                service.availableBytes = 1000000000000ULL;
                service.blocks = 1000;
                service.path = "/test/path";

                entry.value.resize(registryLogEntry.packedSize());
                BincodeBuf buf((char*)entry.value.data(), entry.value.size());
                registryLogEntry.pack(buf);
                buf.ensureFinished();
            }
        }

        db->processLogEntries(logEntries, writeResults);
        REQUIRE(writeResults.size() == logEntries.size());

        // Calculate distribution statistics
        int minServices = INT_MAX;
        int maxServices = 0;
        for (int shardIdx = 0; shardIdx < 256; ++shardIdx) {
            std::vector<BlockServiceInfoShort> shardServices;
            db->shardBlockServices(ShardId(shardIdx), shardServices);
            minServices = std::min(minServices, (int)shardServices.size());
            maxServices = std::max(maxServices, (int)shardServices.size());
        }

        // With even distribution and 256 services per 30 FDs
        // each shard should have exactly 30 services
        CHECK(minServices == 30);
        CHECK(maxServices == minServices);
    }
}

TEST_CASE("ShardLeaderClearsOtherReplicas") {
    RegistryOptions options;
    TempRegistryDB db(LogLevel::LOG_ERROR);
    db.open(options);

    std::vector<LogsDBLogEntry> logEntries;
    std::vector<RegistryDBWriteResult> writeResults;
    AddrsInfo addrsInfo;
    parseIpv4Addr("1.2.3.4:8080", addrsInfo.addrs[0]);

    auto loc2 = LocationId(42);

    // Create second location
    {
        auto& entry = logEntries.emplace_back();
        entry.idx = db->lastAppliedLogEntry() + 1;
        RegistryDBLogEntry registryLogEntry;
        registryLogEntry.entryTime = ternNow();
        auto& reqContainer = registryLogEntry.requests.els.emplace_back();
        auto& req = reqContainer.setCreateLocation();
        req.id = loc2;
        req.name = "loc2";
        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();
    }
    db->processLogEntries(logEntries, writeResults);
    REQUIRE(writeResults.size() == 1);
    CHECK(writeResults[0].err == TernError::NO_ERROR);

    // Register shard replica 0 (shardId=1) as leader in both locations
    logEntries.clear();
    writeResults.clear();
    {
        auto& entry = logEntries.emplace_back();
        entry.idx = db->lastAppliedLogEntry() + 1;
        RegistryDBLogEntry registryLogEntry;
        registryLogEntry.entryTime = ternNow();
        {
            auto& reqContainer = registryLogEntry.requests.els.emplace_back();
            auto& req = reqContainer.setRegisterShard();
            req.location = DEFAULT_LOCATION;
            req.shrid = ShardReplicaId(ShardId(1), ReplicaId(0));
            req.isLeader = true;
            req.addrs = addrsInfo;
        }
        {
            auto& reqContainer = registryLogEntry.requests.els.emplace_back();
            auto& req = reqContainer.setRegisterShard();
            req.location = loc2;
            req.shrid = ShardReplicaId(ShardId(1), ReplicaId(0));
            req.isLeader = true;
            req.addrs = addrsInfo;
        }
        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();
    }
    db->processLogEntries(logEntries, writeResults);
    REQUIRE(writeResults.size() == 2);
    CHECK(writeResults[0].err == TernError::NO_ERROR);
    CHECK(writeResults[1].err == TernError::NO_ERROR);

    // Transfer leader to replica 1 in DEFAULT_LOCATION via register or move
    logEntries.clear();
    writeResults.clear();
    SUBCASE("viaRegister") {
        auto& entry = logEntries.emplace_back();
        entry.idx = db->lastAppliedLogEntry() + 1;
        RegistryDBLogEntry registryLogEntry;
        registryLogEntry.entryTime = ternNow();
        auto& reqContainer = registryLogEntry.requests.els.emplace_back();
        auto& req = reqContainer.setRegisterShard();
        req.location = DEFAULT_LOCATION;
        req.shrid = ShardReplicaId(ShardId(1), ReplicaId(1));
        req.isLeader = true;
        req.addrs = addrsInfo;
        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();
    }
    SUBCASE("viaMove") {
        auto& entry = logEntries.emplace_back();
        entry.idx = db->lastAppliedLogEntry() + 1;
        RegistryDBLogEntry registryLogEntry;
        registryLogEntry.entryTime = ternNow();
        auto& reqContainer = registryLogEntry.requests.els.emplace_back();
        auto& req = reqContainer.setMoveShardLeader();
        req.location = DEFAULT_LOCATION;
        req.shrid = ShardReplicaId(ShardId(1), ReplicaId(1));
        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();
    }
    db->processLogEntries(logEntries, writeResults);
    REQUIRE(writeResults.size() == 1);
    CHECK(writeResults[0].err == TernError::NO_ERROR);

    // Verify DEFAULT_LOCATION: replica 0 cleared, replica 1 is leader
    // Verify loc2: replica 0 still leader (untouched by DEFAULT_LOCATION change)
    std::vector<FullShardInfo> shards;
    db->shards(shards);
    for (const auto& shard : shards) {
        if (shard.id.shardId() == ShardId(1)) {
            if (shard.locationId == DEFAULT_LOCATION) {
                if (shard.id.replicaId() == ReplicaId(0)) {
                    CHECK(shard.isLeader == false);
                } else if (shard.id.replicaId() == ReplicaId(1)) {
                    CHECK(shard.isLeader == true);
                }
            } else if (shard.locationId == loc2) {
                if (shard.id.replicaId() == ReplicaId(0)) {
                    CHECK(shard.isLeader == true);
                }
            }
        }
    }
}

TEST_CASE("CdcLeaderClearsOtherReplicas") {
    RegistryOptions options;
    TempRegistryDB db(LogLevel::LOG_ERROR);
    db.open(options);

    std::vector<LogsDBLogEntry> logEntries;
    std::vector<RegistryDBWriteResult> writeResults;
    AddrsInfo addrsInfo;
    parseIpv4Addr("1.2.3.4:8080", addrsInfo.addrs[0]);

    auto loc2 = LocationId(42);

    // Create second location
    {
        auto& entry = logEntries.emplace_back();
        entry.idx = db->lastAppliedLogEntry() + 1;
        RegistryDBLogEntry registryLogEntry;
        registryLogEntry.entryTime = ternNow();
        auto& reqContainer = registryLogEntry.requests.els.emplace_back();
        auto& req = reqContainer.setCreateLocation();
        req.id = loc2;
        req.name = "loc2";
        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();
    }
    db->processLogEntries(logEntries, writeResults);
    REQUIRE(writeResults.size() == 1);
    CHECK(writeResults[0].err == TernError::NO_ERROR);

    // Register CDC replica 0 as leader in both locations
    logEntries.clear();
    writeResults.clear();
    {
        auto& entry = logEntries.emplace_back();
        entry.idx = db->lastAppliedLogEntry() + 1;
        RegistryDBLogEntry registryLogEntry;
        registryLogEntry.entryTime = ternNow();
        {
            auto& reqContainer = registryLogEntry.requests.els.emplace_back();
            auto& req = reqContainer.setRegisterCdc();
            req.location = DEFAULT_LOCATION;
            req.replica = ReplicaId(0);
            req.isLeader = true;
            req.addrs = addrsInfo;
        }
        {
            auto& reqContainer = registryLogEntry.requests.els.emplace_back();
            auto& req = reqContainer.setRegisterCdc();
            req.location = loc2;
            req.replica = ReplicaId(0);
            req.isLeader = true;
            req.addrs = addrsInfo;
        }
        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();
    }
    db->processLogEntries(logEntries, writeResults);
    REQUIRE(writeResults.size() == 2);
    CHECK(writeResults[0].err == TernError::NO_ERROR);
    CHECK(writeResults[1].err == TernError::NO_ERROR);

    // Transfer leader to replica 1 in DEFAULT_LOCATION via register or move
    logEntries.clear();
    writeResults.clear();
    SUBCASE("viaRegister") {
        auto& entry = logEntries.emplace_back();
        entry.idx = db->lastAppliedLogEntry() + 1;
        RegistryDBLogEntry registryLogEntry;
        registryLogEntry.entryTime = ternNow();
        auto& reqContainer = registryLogEntry.requests.els.emplace_back();
        auto& req = reqContainer.setRegisterCdc();
        req.location = DEFAULT_LOCATION;
        req.replica = ReplicaId(1);
        req.isLeader = true;
        req.addrs = addrsInfo;
        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();
    }
    SUBCASE("viaMove") {
        auto& entry = logEntries.emplace_back();
        entry.idx = db->lastAppliedLogEntry() + 1;
        RegistryDBLogEntry registryLogEntry;
        registryLogEntry.entryTime = ternNow();
        auto& reqContainer = registryLogEntry.requests.els.emplace_back();
        auto& req = reqContainer.setMoveCdcLeader();
        req.location = DEFAULT_LOCATION;
        req.replica = ReplicaId(1);
        entry.value.resize(registryLogEntry.packedSize());
        BincodeBuf buf((char*)entry.value.data(), entry.value.size());
        registryLogEntry.pack(buf);
        buf.ensureFinished();
    }
    db->processLogEntries(logEntries, writeResults);
    REQUIRE(writeResults.size() == 1);
    CHECK(writeResults[0].err == TernError::NO_ERROR);

    // Verify DEFAULT_LOCATION: replica 0 cleared, replica 1 is leader
    // Verify loc2: replica 0 still leader (untouched by DEFAULT_LOCATION change)
    std::vector<CdcInfo> cdcs;
    db->cdcs(cdcs);
    for (const auto& cdc : cdcs) {
        if (cdc.locationId == DEFAULT_LOCATION) {
            if (cdc.replicaId == ReplicaId(0)) {
                CHECK(cdc.isLeader == false);
            } else if (cdc.replicaId == ReplicaId(1)) {
                CHECK(cdc.isLeader == true);
            }
        } else if (cdc.locationId == loc2) {
            if (cdc.replicaId == ReplicaId(0)) {
                CHECK(cdc.isLeader == true);
            }
        }
    }
}

static void applyRegistryRequest(TempRegistryDB& db, const std::function<void(RegistryReqContainer&)>& fill) {
    std::vector<LogsDBLogEntry> logEntries;
    std::vector<RegistryDBWriteResult> writeResults;
    auto& entry = logEntries.emplace_back();
    entry.idx = db->lastAppliedLogEntry() + 1;
    RegistryDBLogEntry registryLogEntry;
    registryLogEntry.entryTime = ternNow();
    fill(registryLogEntry.requests.els.emplace_back());
    entry.value.resize(registryLogEntry.packedSize());
    BincodeBuf buf((char*)entry.value.data(), entry.value.size());
    registryLogEntry.pack(buf);
    buf.ensureFinished();
    db->processLogEntries(logEntries, writeResults);
    REQUIRE(writeResults.size() == 1);
    CHECK(writeResults[0].err == TernError::NO_ERROR);
}

TEST_CASE("ShardRegisterKeepsLeader") {
    RegistryOptions options;
    TempRegistryDB db(LogLevel::LOG_ERROR);
    db.open(options);

    AddrsInfo addrsInfo;
    parseIpv4Addr("1.2.3.4:8080", addrsInfo.addrs[0]);

    auto registerShard = [&](uint8_t replica, bool isLeader) {
        applyRegistryRequest(db, [&](RegistryReqContainer& reqContainer) {
            auto& req = reqContainer.setRegisterShard();
            req.location = DEFAULT_LOCATION;
            req.shrid = ShardReplicaId(ShardId(1), ReplicaId(replica));
            req.isLeader = isLeader;
            req.addrs = addrsInfo;
        });
    };
    auto isLeader = [&](uint8_t replica) {
        std::vector<FullShardInfo> shards;
        db->shards(shards);
        for (const auto& shard : shards) {
            if (shard.locationId == DEFAULT_LOCATION && shard.id == ShardReplicaId(ShardId(1), ReplicaId(replica))) {
                return shard.isLeader;
            }
        }
        FAIL("replica not found");
        return false;
    };

    // bootstrap: no leader until one is advertised
    registerShard(4, false);
    CHECK(isLeader(4) == false);
    registerShard(4, true);
    CHECK(isLeader(4) == true);

    // restart: the first registration is non-leader
    registerShard(4, false);
    CHECK(isLeader(4) == true);

    registerShard(0, false);
    CHECK(isLeader(0) == false);
    CHECK(isLeader(4) == true);

    registerShard(0, true);
    CHECK(isLeader(0) == true);
    CHECK(isLeader(4) == false);

    applyRegistryRequest(db, [&](RegistryReqContainer& reqContainer) {
        auto& req = reqContainer.setClearShardInfo();
        req.location = DEFAULT_LOCATION;
        req.shrid = ShardReplicaId(ShardId(1), ReplicaId(0));
    });
    CHECK(isLeader(0) == false);
}

TEST_CASE("CdcRegisterKeepsLeader") {
    RegistryOptions options;
    TempRegistryDB db(LogLevel::LOG_ERROR);
    db.open(options);

    AddrsInfo addrsInfo;
    parseIpv4Addr("1.2.3.4:8080", addrsInfo.addrs[0]);

    auto registerCdc = [&](uint8_t replica, bool isLeader) {
        applyRegistryRequest(db, [&](RegistryReqContainer& reqContainer) {
            auto& req = reqContainer.setRegisterCdc();
            req.location = DEFAULT_LOCATION;
            req.replica = ReplicaId(replica);
            req.isLeader = isLeader;
            req.addrs = addrsInfo;
        });
    };
    auto isLeader = [&](uint8_t replica) {
        std::vector<CdcInfo> cdcs;
        db->cdcs(cdcs);
        for (const auto& cdc : cdcs) {
            if (cdc.locationId == DEFAULT_LOCATION && cdc.replicaId == ReplicaId(replica)) {
                return cdc.isLeader;
            }
        }
        FAIL("replica not found");
        return false;
    };

    registerCdc(4, false);
    CHECK(isLeader(4) == false);
    registerCdc(4, true);
    CHECK(isLeader(4) == true);

    registerCdc(4, false);
    CHECK(isLeader(4) == true);

    registerCdc(0, true);
    CHECK(isLeader(0) == true);
    CHECK(isLeader(4) == false);
}

static FullBlockServiceInfo testBlockService(uint64_t id, uint8_t storageClass, const char* failureDomain, BlockServiceFlags flags, bool hasFiles) {
    FullBlockServiceInfo bs;
    bs.id = BlockServiceId(id);
    bs.locationId = DEFAULT_LOCATION;
    bs.storageClass = storageClass;
    bs.failureDomain.name = failureDomain;
    bs.flags = flags;
    bs.hasFiles = hasFiles;
    bs.path = std::string(failureDomain) + ":/storage/" + std::to_string(id);
    return bs;
}

TEST_CASE("UnreadableFailureDomains") {
    std::vector<FullBlockServiceInfo> services = {
        // two in one failure domain count once
        testBlockService(1, HDD_STORAGE, "fd1", BlockServiceFlags::DECOMMISSIONED, true),
        testBlockService(2, HDD_STORAGE, "fd1", BlockServiceFlags::STALE, true),
        testBlockService(3, HDD_STORAGE, "fd2", BlockServiceFlags::NO_READ, true),
        // readable, or without files
        testBlockService(4, HDD_STORAGE, "fd3", BlockServiceFlags::NO_WRITE, true),
        testBlockService(5, HDD_STORAGE, "fd4", BlockServiceFlags::DECOMMISSIONED, false),
        testBlockService(6, FLASH_STORAGE, "fd1", BlockServiceFlags::EMPTY, true),
    };
    auto unreadable = unreadableFailureDomains(services);
    REQUIRE(unreadable.size() == 1);
    CHECK(unreadable[0].locationId == DEFAULT_LOCATION);
    CHECK(unreadable[0].storageClass == HDD_STORAGE);
    CHECK(unreadable[0].count == 2);
}

TEST_CASE("DecommissionMetrics") {
    auto now = ternNow();
    std::vector<FullBlockServiceInfo> services = {
        testBlockService(0x10, HDD_STORAGE, "host one", BlockServiceFlags::DECOMMISSIONED, true),
        testBlockService(0x20, HDD_STORAGE, "host2", BlockServiceFlags::DECOMMISSIONED, false),
        testBlockService(0x30, HDD_STORAGE, "host3", BlockServiceFlags::STALE, true),
        testBlockService(0x40, FLASH_STORAGE, "host4", BlockServiceFlags::EMPTY, true),
    };
    services[0].lastInfoChange = now - 90_mins;
    MetricsBuilder metrics;
    decommissionMetrics(metrics, services, 4, now);
    std::vector<std::string> lines;
    std::stringstream ss(metrics.payload());
    for (std::string line; std::getline(ss, line);) {
        // drop the timestamp
        lines.push_back(line.substr(0, line.rfind(' ')));
    }
    std::vector<std::string> expected = {
        "eggsfs_registry_decommissioned_block_service,blockservice=0x0000000000000010,location=0,storageclass=HDD,failuredomain=host-one,pathprefix=host-one "
            "decommissioned_at=" + std::to_string(services[0].lastInfoChange.ns / 1'000'000'000ull) + "i,age=5400i",
        "eggsfs_registry_unreadable_failure_domains,location=0,storageclass=HDD count=2i,limit=4i",
        "eggsfs_registry_decommissioned_block_services,location=0,storageclass=HDD count=2i,with_files=1i",
        "eggsfs_registry_unreadable_failure_domains,location=0,storageclass=FLASH count=0i,limit=4i",
        "eggsfs_registry_decommissioned_block_services,location=0,storageclass=FLASH count=0i,with_files=0i",
    };
    // groups come out in no particular order
    std::sort(lines.begin(), lines.end());
    std::sort(expected.begin(), expected.end());
    CHECK(lines == expected);
}
