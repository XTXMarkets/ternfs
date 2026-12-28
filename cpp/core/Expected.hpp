// Copyright 2025 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: Apache-2.0 WITH LLVM-exception

#pragma once

#include <optional>
#include <type_traits>
#include <utility>
#include <variant>

#include "Assert.hpp"

// clang's -Wconsumed uses these to reject using an Expected's value before
// checking for an error. Other compilers don't have the analysis.
// `unconsumed` means a value is present. `consumed` means an Expected has an
// error or an Optional is empty.
#if defined(__clang__)
    #define TERN_CONSUMABLE(state) [[clang::consumable(state)]]
    #define TERN_RETURN_TYPESTATE(state) [[clang::return_typestate(state)]]
    #define TERN_TEST_TYPESTATE(state) [[clang::test_typestate(state)]]
    #define TERN_SET_TYPESTATE(state) [[clang::set_typestate(state)]]
    #define TERN_CALLABLE_WHEN(...) [[clang::callable_when(__VA_ARGS__)]]
#else
    #define TERN_CONSUMABLE(state)
    #define TERN_RETURN_TYPESTATE(state)
    #define TERN_TEST_TYPESTATE(state)
    #define TERN_SET_TYPESTATE(state)
    #define TERN_CALLABLE_WHEN(...)
#endif

// The error of a failed Expected, like std::unexpected: `return Unexpected(err);`.
template<typename E>
class Unexpected {
    E _err;
public:
    explicit Unexpected(E err) : _err(std::move(err)) {}

    const E& error() const {
        return _err;
    }
};

template<typename T>
struct IsUnexpected : std::false_type {};

template<typename E>
struct IsUnexpected<Unexpected<E>> : std::true_type {};

template<typename T>
inline constexpr bool is_unexpected_v = IsUnexpected<T>::value;

// std::expected (which needs C++23), except that using the value without
// checking for an error first does not compile with clang (-Wconsumed), and is
// an assertion failure rather than undefined behaviour at runtime. Check with
// operator bool or has_value():
//
//     auto nameHash = _getDirectoryAndHash(...);
//     if (!nameHash) {
//         return nameHash.error();
//     }
//     key().setNameHash(*nameHash);
//
// value() checks at runtime only, for when an error is a bug, or when the check
// is too far away for the analysis to see. The analysis does not understand
// comparisons such as `has_value() == false`, and does not look inside lambdas.
template<typename T, typename E>
class [[nodiscard]] TERN_CONSUMABLE(unknown) Expected {
    std::variant<T, E> _inner;
public:
    TERN_RETURN_TYPESTATE(unknown) Expected() = default;

    template<typename U>
        requires (!std::is_same_v<std::remove_cvref_t<U>, Expected> && !is_unexpected_v<std::remove_cvref_t<U>> && std::is_constructible_v<T, U&&>)
    TERN_RETURN_TYPESTATE(unknown) Expected(U&& value) : _inner(std::in_place_index<0>, std::forward<U>(value)) {}

    template<typename G>
        requires std::is_constructible_v<E, const G&>
    TERN_RETURN_TYPESTATE(unknown) Expected(const Unexpected<G>& unexpected) : _inner(std::in_place_index<1>, unexpected.error()) {}

    TERN_RETURN_TYPESTATE(unknown) Expected(Expected&&) = default;
    Expected& operator=(Expected&&) = default;

    TERN_TEST_TYPESTATE(unconsumed) bool has_value() const noexcept {
        return _inner.index() == 0;
    }

    TERN_TEST_TYPESTATE(unconsumed) explicit operator bool() const noexcept {
        return _inner.index() == 0;
    }

    TERN_CALLABLE_WHEN("unconsumed") T* operator->() {
        return &_checkedValue();
    }

    TERN_CALLABLE_WHEN("unconsumed") const T* operator->() const {
        return &_checkedValue();
    }

    TERN_CALLABLE_WHEN("unconsumed") T& operator*() {
        return _checkedValue();
    }

    TERN_CALLABLE_WHEN("unconsumed") const T& operator*() const {
        return _checkedValue();
    }

    TERN_SET_TYPESTATE(unconsumed) T& value() {
        return _checkedValue();
    }

    const E& error() const {
        ALWAYS_ASSERT(_inner.index() == 1);
        return std::get<1>(_inner);
    }

    template<typename G>
    E error_or(G&& otherwise) const {
        return _inner.index() == 0 ? static_cast<E>(std::forward<G>(otherwise)) : std::get<1>(_inner);
    }

private:
    T& _checkedValue() {
        ALWAYS_ASSERT(_inner.index() == 0, "unexpected error %s", std::get<1>(_inner));
        return std::get<0>(_inner);
    }

    const T& _checkedValue() const {
        ALWAYS_ASSERT(_inner.index() == 0, "unexpected error %s", std::get<1>(_inner));
        return std::get<0>(_inner);
    }
};

// std::optional, checked like Expected: using the value without checking for
// it first does not compile with clang (-Wconsumed), and is an assertion
// failure rather than undefined behaviour at runtime.
template<typename T>
class [[nodiscard]] TERN_CONSUMABLE(unknown) Optional {
    std::optional<T> _inner;
public:
    TERN_RETURN_TYPESTATE(unknown) Optional() = default;

    TERN_RETURN_TYPESTATE(unknown) Optional(std::nullopt_t) {}

    template<typename U>
        requires (!std::is_same_v<std::remove_cvref_t<U>, Optional> && !std::is_same_v<std::remove_cvref_t<U>, std::nullopt_t> && std::is_constructible_v<T, U&&>)
    TERN_RETURN_TYPESTATE(unknown) Optional(U&& value) : _inner(std::in_place, std::forward<U>(value)) {}

    TERN_RETURN_TYPESTATE(unknown) Optional(Optional&&) = default;
    Optional& operator=(Optional&&) = default;

    TERN_TEST_TYPESTATE(unconsumed) bool has_value() const noexcept {
        return _inner.has_value();
    }

    TERN_TEST_TYPESTATE(unconsumed) explicit operator bool() const noexcept {
        return _inner.has_value();
    }

    TERN_CALLABLE_WHEN("unconsumed") T* operator->() {
        return &_checkedValue();
    }

    TERN_CALLABLE_WHEN("unconsumed") const T* operator->() const {
        return &_checkedValue();
    }

    TERN_CALLABLE_WHEN("unconsumed") T& operator*() {
        return _checkedValue();
    }

    TERN_CALLABLE_WHEN("unconsumed") const T& operator*() const {
        return _checkedValue();
    }

    TERN_SET_TYPESTATE(unconsumed) T& value() {
        return _checkedValue();
    }

private:
    T& _checkedValue() {
        ALWAYS_ASSERT(_inner.has_value());
        return *_inner;
    }

    const T& _checkedValue() const {
        ALWAYS_ASSERT(_inner.has_value());
        return *_inner;
    }
};
