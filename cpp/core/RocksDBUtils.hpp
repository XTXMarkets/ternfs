// Copyright 2025 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: Apache-2.0 WITH LLVM-exception

#pragma once

#include <concepts>
#include <memory>
#include <rocksdb/db.h>
#include <rocksdb/statistics.h>
#include <rocksdb/utilities/transaction.h>

#include "Assert.hpp"
#include "Bincode.hpp"
#include "Msgs.hpp"
#include "Env.hpp"
#include "Expected.hpp"

#define ROCKS_DB_CHECKED_MSG(status, ...) \
    do { \
        if (unlikely(!status.ok())) { \
            throw RocksDBException(__LINE__, SHORT_FILE, removeTemplates(__PRETTY_FUNCTION__).c_str(), status, VALIDATE_FORMAT(__VA_ARGS__)); \
        } \
    } while (false)

#define ROCKS_DB_CHECKED(status) \
    do { \
        if (unlikely(!status.ok())) { \
            throw RocksDBException(__LINE__, SHORT_FILE, removeTemplates(__PRETTY_FUNCTION__).c_str(), status); \
        } \
    } while (false)

class RocksDBException : public AbstractException {
public:
    template <typename ... Args>
    RocksDBException(int line, const char *file, const char *function, rocksdb::Status status, const char *fmt, Args ... args) {
        std::stringstream ss;
        ss << "RocksDBException(" << file << "@" << line << ", " << status.ToString() << "):\n";
        format_pack(ss, fmt, args...);
        _msg = ss.str();
    }

    RocksDBException(int line, const char *file, const char *function, rocksdb::Status status) {
        std::stringstream ss;
        ss << "RocksDBException(" << file << "@" << line << ", " << status.ToString() << ")";
        _msg = ss.str();
    }

    virtual const char *what() const throw() override {
        return _msg.c_str();
    };
private:
    std::string _msg;
};

// A field view is the size of a pointer and stores a pointer to its bytes.
template<typename T>
    concept TrivialFields = (sizeof(T) == sizeof(char*)) && requires {
        { &T::_data } -> std::same_as<char* T::*>;
    };

// An inline buffer of T::MAX_SIZE, for fixed-size keys and values that are built and then written.
template<typename T>
struct StaticValue {
private:
    static_assert(TrivialFields<T>);
    std::array<char, T::MAX_SIZE> _data;
public:
    StaticValue(const StaticValue& other) {
        memcpy(_data.data(), other._data.data(), T::MAX_SIZE);
    }

    StaticValue(const T other) {
        memset(_data.data(), 0, T::MAX_SIZE);
        memcpy(_data.data(), other._data, other.size());
    }

    StaticValue& operator=(const StaticValue& other) {
        if (this == &other) { return *this; }
        memcpy(_data.data(), other._data.data(), T::MAX_SIZE);
        return *this;
    }

    StaticValue() = default;

    rocksdb::Slice toSlice() const {
        return rocksdb::Slice(&_data[0], operator()().size());
    }

    T operator()() {
        T val;
        val._data = &_data[0];
        return val;
    }

    const T operator()() const {
        T val;
        val._data = (char*)&_data[0];
        return val;
    }
};

// no storage, a view of bytes someone else owns, such as a std::string a value was read into, or an iterator's current slice.
template<typename T>
struct ExternalValue {
private:
    static_assert(TrivialFields<T>);
    T _val;
public:
    ExternalValue() {
        _val._data = nullptr;
    }
    ExternalValue(char* data, size_t size) {
        _val._data = data;
        _val.checkSize(size);
    }
    ExternalValue(std::string& s): ExternalValue(s.data(), s.size()) {}

    static const ExternalValue<T> FromSlice(const rocksdb::Slice& slice) {
        return ExternalValue((char*)slice.data(), slice.size());
    }

    // TODO make this have some dangerous name, since it's easy to make mistakes
    // when manipulating external values
    T operator()() {
        return _val;
    }

    const T operator()() const {
        return _val;
    }

    rocksdb::Slice toSlice() {
        return rocksdb::Slice(_val._data, _val.size());
    }
};

// A value in a buffer of its own, which can be modified and moved. It is built
// with T::calcSize and T::afterAlloc:
//
//     OwnedValue<DirectoryBody> dir(info);
//     dir.setOwnerId(ownerId);
//
// or read from the DB with DbGet(). Getters return values that are only read
// as a const OwnedValue.
//
// The base is a view of the bytes. Moves rebind its pointer without carrying
// over any other state from the base.
template<TrivialFields T>
    requires (!std::is_final_v<T> && std::is_default_constructible_v<T>) &&
        requires (T& value, const T& readOnly) {
            value.checkSize(size_t{});
            { readOnly.size() } -> std::convertible_to<size_t>;
        }
struct OwnedValue : T {
private:
    std::string _buf;

    void _reset() {
        T::_data = _buf.empty() ? nullptr : _buf.data();
    }

public:
    // Takes the bytes of a value read from the DB.
    explicit OwnedValue(std::string&& buf) : T(), _buf(std::move(buf)) {
        _reset();
        T::checkSize(_buf.size());
    }

    template<typename ...Args>
        requires requires (T& value, Args&&... args) {
            { T::calcSize(std::forward<Args>(args)...) } -> std::convertible_to<size_t>;
            value.afterAlloc(std::forward<Args>(args)...);
        }
    OwnedValue(Args&&... args) : T() {
        size_t sz = T::calcSize(std::forward<Args>(args)...);
        _buf.resize(sz);
        _reset();
        T::afterAlloc(std::forward<Args>(args)...);
        ALWAYS_ASSERT(T::size() == sz);
    }

    OwnedValue(const OwnedValue&) = delete;
    OwnedValue& operator=(const OwnedValue&) = delete;

    OwnedValue(OwnedValue&& other) noexcept : T(), _buf(std::move(other._buf)) {
        _reset();
        other._buf.clear();
        static_cast<T&>(other)._data = nullptr;
    }

    OwnedValue& operator=(OwnedValue&& other) noexcept {
        _buf = std::move(other._buf);
        _reset();
        other._buf.clear();
        static_cast<T&>(other)._data = nullptr;
        return *this;
    }

    rocksdb::Slice toSlice() const {
        return rocksdb::Slice(_buf.data(), T::size());
    }
};

// Reads a value from a rocksdb::DB or a rocksdb::Transaction, or nothing if it
// doesn't exist. Other errors throw as ROCKS_DB_CHECKED does.
template<typename T, typename DB>
Optional<OwnedValue<T>> DbGet(DB* db, const rocksdb::ReadOptions& options, rocksdb::ColumnFamilyHandle* cf, const rocksdb::Slice& key) {
    std::string buf;
    auto status = db->Get(options, cf, key, &buf);
    if (status.IsNotFound()) {
        return std::nullopt;
    }
    ROCKS_DB_CHECKED(status);
    return OwnedValue<T>(std::move(buf));
}

// Reads a value that must exist, from a rocksdb::DB or a rocksdb::Transaction.
// If it doesn't, or on any other error, throws as ROCKS_DB_CHECKED does.
template<typename T, typename DB>
OwnedValue<T> DbGetExisting(DB* db, const rocksdb::ReadOptions& options, rocksdb::ColumnFamilyHandle* cf, const rocksdb::Slice& key) {
    std::string buf;
    ROCKS_DB_CHECKED(db->Get(options, cf, key, &buf));
    return OwnedValue<T>(std::move(buf));
}

// We use byteswap to go from LE to BE, and vice-versa.
static_assert(std::endian::native == std::endian::little);

#define LE_VAL(type, name, setName, offset) \
    type name() const { \
        type x; \
        memcpy(&x, _data+offset, sizeof(x)); \
        return x; \
    } \
    void setName(type x) { \
        memcpy(_data+offset, &x, sizeof(x)); \
    }

#define BYTES_VAL(name, setName, offset) \
    BincodeBytesRef name() const { \
        return BincodeBytesRef((const char*)(_data+offset+1), (uint8_t)(int)*(_data+offset)); \
    } \
    void setName(const BincodeBytesRef& bytes) { \
        *(_data+offset) = (char)(int)bytes.size(); \
        memcpy(_data+offset+1, bytes.data(), bytes.size()); \
    }

// Actually needed to avoid confusing cpp with commas 🤪
template<size_t sz>
using FBytesArr = std::array<uint8_t, sz>;

#define FBYTES_VAL(sz, getName, setName, offset) \
    FBytesArr<sz> getName() const { \
        FBytesArr<sz> bs; \
        memcpy(bs.data(), _data+offset, sz); \
        return bs; \
    } \
    void setName(const FBytesArr<sz>& bs) { \
        memcpy(_data+offset, bs.data(), sz); \
    }

template<size_t sz>
struct FieldToBE;

template<>
struct FieldToBE<8> {
    using Scalar = uint64_t;
    static inline Scalar bswap(Scalar x) {
        return __builtin_bswap64(x);
    }
};

template<>
struct FieldToBE<4> {
    using Scalar = uint32_t;
    static inline Scalar bswap(Scalar x) {
        return __builtin_bswap32(x);
    }
};

template<>
struct FieldToBE<2> {
    using Scalar = uint16_t;
    static inline Scalar bswap(Scalar x) {
        return __builtin_bswap16(x);
    }
};

template<>
struct FieldToBE<1> {
    using Scalar = uint8_t;
    static inline Scalar bswap(Scalar x) { return x; }
};


#define BE_VAL(type, name, setName, offset) \
    type name() const { \
        FieldToBE<sizeof(type)>::Scalar x; \
        memcpy(&x, _data+offset, sizeof(x)); \
        x = FieldToBE<sizeof(type)>::bswap(x); /* BE -> LE */ \
        type v; \
        memcpy(&v, (char*)&x, sizeof(x)); \
        return v; \
    } \
    void setName(type v) { \
        FieldToBE<sizeof(type)>::Scalar x; \
        memcpy(&x, (char*)&v, sizeof(type)); \
        x = FieldToBE<sizeof(type)>::bswap(x); /* LE -> BE */ \
        memcpy(_data+offset, &x, sizeof(x)); \
    }

// See <https://www.scs.stanford.edu/~dm/blog/va-opt.html>
// for the reasoning behind this horror.

#define PARENS ()

#define EXPAND(arg) EXPAND1(EXPAND1(EXPAND1(EXPAND1(arg))))
#define EXPAND1(arg) EXPAND2(EXPAND2(EXPAND2(EXPAND2(arg))))
#define EXPAND2(arg) EXPAND3(EXPAND3(EXPAND3(EXPAND3(arg))))
#define EXPAND3(arg) arg

#define FIELDS_HELPER(offset, which, ...) \
  which##_FIELDS_AGAIN PARENS (offset __VA_OPT__(,) __VA_ARGS__)
#define FIELDS_AGAIN() FIELDS_HELPER

#define FIELDS(...) \
    char* _data; \
    EXPAND(FIELDS_HELPER(0, __VA_ARGS__))

#define END_FIELDS(offset)
#define END_FIELDS_AGAIN() END_FIELDS

#define LE_FIELDS(offset, type, name, setName, ...) \
    LE_VAL(type, name, setName, offset) \
    FIELDS_AGAIN PARENS ((offset)+sizeof(type), __VA_ARGS__)
#define LE_FIELDS_AGAIN() LE_FIELDS

#define BYTES_FIELDS(offset, name, setName, ...) \
    BYTES_VAL(name, setName, offset) \
    FIELDS_AGAIN PARENS ((offset)+1+name().size(), __VA_ARGS__)
#define BYTES_FIELDS_AGAIN() BYTES_FIELDS

#define FBYTES_FIELDS(offset, sz, name, setName, ...) \
    FBYTES_VAL(sz, name, setName, offset) \
    FIELDS_AGAIN PARENS ((offset)+sz, __VA_ARGS__)
#define FBYTES_FIELDS_AGAIN() FBYTES_FIELDS

#define BE_FIELDS(offset, type, name, setName, ...) \
    BE_VAL(type, name, setName, offset) \
    FIELDS_AGAIN PARENS ((offset)+sizeof(type), __VA_ARGS__)
#define BE_FIELDS_AGAIN() BE_FIELDS

#define EMIT_OFFSET_FIELDS(offset, name, ...) \
    static constexpr size_t name = offset; \
    FIELDS_AGAIN PARENS ((offset), __VA_ARGS__)
#define EMIT_OFFSET_FIELDS_AGAIN() EMIT_OFFSET_FIELDS

#define EMIT_SIZE_FIELDS(offset, name, ...) \
    inline size_t name() const { \
        return (offset); \
    }
#define EMIT_SIZE_FIELDS_AGAIN() EMIT_SIZE_FIELDS

// Useful for simple datatypes with a fixed, static size.
#define END_STATIC_FIELDS(offset) \
    static constexpr size_t MAX_SIZE = offset; \
    size_t size() const { return MAX_SIZE; } \
    void checkSize(size_t size) { ALWAYS_ASSERT(size == MAX_SIZE); }
#define END_STATIC_FIELDS_AGAIN() END_STATIC_FIELDS

// When we need a simple u64 value (e.g. log index)
struct U64Value {
    FIELDS(
        LE, uint64_t, u64, setU64,
        END_STATIC
    )

    static StaticValue<U64Value> Static(uint64_t x) {
        auto v = StaticValue<U64Value>();
        v().setU64(x);
        return v;
    }
};

struct I64Value {
    FIELDS(
        LE, int64_t, i64, setI64,
        END_STATIC,
    )

    static StaticValue<I64Value> Static(int64_t x) {
        auto v = StaticValue<I64Value>();
        v().setI64(x);
        return v;
    }
};

// When we need a simple u64 key (e.g. log index)
struct U64Key {
    FIELDS(
        BE, uint64_t, u64, setU64,
        END_STATIC
    )

    static StaticValue<U64Key> Static(uint64_t x) {
        auto v = StaticValue<U64Key>();
        v().setU64(x);
        return v;
    }
};

// When we need an InodeId key. We mostly do not need them to be ordered
// (and therefore BE), but it does make it a bit nicer to be able to traverse
// them like that.
struct InodeIdKey {
    FIELDS(
        BE, InodeId, id, setId,
        END_STATIC
    )

    static StaticValue<InodeIdKey> Static(InodeId id) {
        auto x = StaticValue<InodeIdKey>();
        x().setId(id);
        return x;
    }
};

template<typename A>
std::string bincodeToRocksValue(const A& v) {
    std::string buf;
    buf.resize(v.packedSize());
    BincodeBuf bbuf(buf);
    v.pack(bbuf);
    ALWAYS_ASSERT(bbuf.remaining() == 0, "expected no remaining bytes, got %s", bbuf.remaining());
    return buf;
}

template<typename A>
void bincodeFromRocksValue(const rocksdb::Slice& value, A& v) {
    BincodeBuf bbuf((char*)value.data(), value.size());
    v.unpack(bbuf);
    ALWAYS_ASSERT(bbuf.remaining() == 0);
}

struct InodeIdValue {
    FIELDS(
        LE, InodeId, id, setId,
        END_STATIC
    )

    static StaticValue<InodeIdValue> Static(InodeId id) {
        auto x = StaticValue<InodeIdValue>();
        x().setId(id);
        return x;
    }
};

std::shared_ptr<rocksdb::MergeOperator> CreateInt64AddOperator();

void rocksDBMetrics(Env& env, rocksdb::DB* db, const rocksdb::Statistics& statistics, std::unordered_map<std::string, uint64_t>& stats);
