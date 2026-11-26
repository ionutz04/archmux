// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package api

import (
	"errors"
	"fmt"
	"net/http"
)

// Error is the error type returned by handlers. The server renders it as
// application/problem+json:
//
//	{"status":404,"code":"not_found","detail":"VM 100 not found","fields":{...}}
type Error struct {
	Status int               `json:"status"`
	Code   string            `json:"code"`
	Detail string            `json:"detail"`
	Fields map[string]string `json:"fields,omitempty"` // per-parameter validation errors
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Detail) }

// Machine-readable error codes. Clients (CLI, Ansible) switch on these.
const (
	CodeBadRequest   = "bad_request"
	CodeValidation   = "validation_failed"
	CodeUnauthorized = "unauthorized"
	CodeForbidden    = "forbidden"
	CodeNotFound     = "not_found"
	CodeConflict     = "conflict"      // already exists, digest mismatch
	CodeLocked       = "locked"        // guest lock held
	CodeNoQuorum     = "no_quorum"     // cluster write without quorum
	CodeNodeOffline  = "node_offline"  // forwarding target unreachable
	CodeNotSupported = "not_supported" // storage/backend lacks the feature
	CodeInternal     = "internal"
	CodeUnavailable  = "unavailable"  // dependency (libvirt, tailscaled) down
	CodeRateLimited  = "rate_limited" // too many failed logins (429)
)

func Errorf(status int, code, format string, args ...any) *Error {
	return &Error{Status: status, Code: code, Detail: fmt.Sprintf(format, args...)}
}

func BadRequest(format string, args ...any) *Error {
	return Errorf(http.StatusBadRequest, CodeBadRequest, format, args...)
}

func NotFound(format string, args ...any) *Error {
	return Errorf(http.StatusNotFound, CodeNotFound, format, args...)
}

func Forbidden(format string, args ...any) *Error {
	return Errorf(http.StatusForbidden, CodeForbidden, format, args...)
}

func Unauthorized(format string, args ...any) *Error {
	return Errorf(http.StatusUnauthorized, CodeUnauthorized, format, args...)
}

func Conflict(format string, args ...any) *Error {
	return Errorf(http.StatusConflict, CodeConflict, format, args...)
}

func Locked(format string, args ...any) *Error {
	return Errorf(http.StatusConflict, CodeLocked, format, args...)
}

func NotSupported(format string, args ...any) *Error {
	return Errorf(http.StatusNotImplemented, CodeNotSupported, format, args...)
}

func Unavailable(format string, args ...any) *Error {
	return Errorf(http.StatusServiceUnavailable, CodeUnavailable, format, args...)
}

func RateLimited(format string, args ...any) *Error {
	return Errorf(http.StatusTooManyRequests, CodeRateLimited, format, args...)
}

// Validation builds a 422 with per-field messages.
func Validation(fields map[string]string) *Error {
	return &Error{Status: http.StatusUnprocessableEntity, Code: CodeValidation, Detail: "parameter validation failed", Fields: fields}
}

// ErrNotImplemented is returned by skeleton stubs.
var ErrNotImplemented = Errorf(http.StatusNotImplemented, CodeNotSupported, "not implemented yet")

// AsError converts any error into *Error (500 internal for unknown errors).
func AsError(err error) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return Errorf(http.StatusInternalServerError, CodeInternal, "%s", err.Error())
}

// IsCode reports whether err is an *Error with the given code.
func IsCode(err error, code string) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == code
}
