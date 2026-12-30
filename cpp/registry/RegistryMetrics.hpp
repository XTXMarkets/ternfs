// Copyright 2025 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

#pragma once

#include <string>
#include <unordered_map>
#include <vector>

#include "Env.hpp"
#include "LogsDB.hpp"
#include "Metrics.hpp"
#include "MsgsGen.hpp"
#include "PeriodicLoop.hpp"
#include "RegistryCommon.hpp"
#include "RegistryDB.hpp"
#include "SharedRocksDB.hpp"


void decommissionMetrics(MetricsBuilder& metrics, const std::vector<FullBlockServiceInfo>& blockServices, uint8_t unreadableLimit, TernTime now);

struct RegistryMetricsInserter : PeriodicLoop {
private:
    const RegistryOptions& _options;
    const RegistryDB& _registryDB;
    const LogsDB& _logsDB;
    SharedRocksDB& _sharedDB;
    XmonNCAlert _sendMetricsAlert;
    MetricsBuilder _metricsBuilder;
    std::vector<FullBlockServiceInfo> _blockServices;
    std::unordered_map<std::string, uint64_t> _rocksDBStats;
public:
    RegistryMetricsInserter(Logger& logger, std::shared_ptr<XmonAgent>& xmon, const RegistryOptions& options, const RegistryDB& registryDB, const LogsDB& logsDB, SharedRocksDB& sharedDB);
    virtual ~RegistryMetricsInserter() = default;

    virtual bool periodicStep() override;
};
