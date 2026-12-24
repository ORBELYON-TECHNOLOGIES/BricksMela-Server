// Package apperr is the one error format of the API (section 25.1):
// {"error":{"code","message","requestId","fields"}}. Never stack traces, SQL
// or secrets: anything that is not an *Error becomes INTERNAL.
package apperr

import (
	"errors"
	"net/http"
	"sort"
	"time"
)

// Code is an error code as the app receives it.
type Code string

// Wire codes. The app maps each one (bm_api ApiClient._codes).
const (
	Validation        Code = "VALIDATION_ERROR"
	BadRequest        Code = "BAD_REQUEST"
	Unauthorized      Code = "UNAUTHORIZED"
	Forbidden         Code = "FORBIDDEN"
	NotFound          Code = "NOT_FOUND"
	Conflict          Code = "CONFLICT"
	RateLimited       Code = "RATE_LIMITED"
	ChallengeRequired Code = "CHALLENGE_REQUIRED"
	InvalidCode       Code = "INVALID_CODE"
	PlanRequired      Code = "PLAN_REQUIRED"
	NumberNotVerified Code = "NUMBER_NOT_VERIFIED"
	FairUseExceeded   Code = "FAIR_USE_EXCEEDED"
	AlreadyTagged     Code = "ALREADY_TAGGED"
	NameMismatch      Code = "NAME_MISMATCH"
	AccountSuspended  Code = "ACCOUNT_SUSPENDED"
	IntegrityFailed   Code = "INTEGRITY_FAILED"
	PromoInvalid      Code = "PROMO_INVALID"
	EmailInUse        Code = "EMAIL_IN_USE"
	WeakPassword      Code = "WEAK_PASSWORD"
	DailyLimit        Code = "DAILY_LIMIT"
	FeatureOff        Code = "FEATURE_OFF"
	Unavailable       Code = "UNAVAILABLE"
	Internal          Code = "INTERNAL"
)

var statusOf = map[Code]int{
	Validation:        http.StatusUnprocessableEntity,
	BadRequest:        http.StatusBadRequest,
	Unauthorized:      http.StatusUnauthorized,
	Forbidden:         http.StatusForbidden,
	NotFound:          http.StatusNotFound,
	Conflict:          http.StatusConflict,
	RateLimited:       http.StatusTooManyRequests,
	ChallengeRequired: http.StatusTooManyRequests,
	InvalidCode:       http.StatusUnprocessableEntity,
	PlanRequired:      http.StatusForbidden,
	NumberNotVerified: http.StatusForbidden,
	FairUseExceeded:   http.StatusTooManyRequests,
	AlreadyTagged:     http.StatusConflict,
	NameMismatch:      http.StatusUnprocessableEntity,
	AccountSuspended:  http.StatusForbidden,
	IntegrityFailed:   http.StatusForbidden,
	PromoInvalid:      http.StatusUnprocessableEntity,
	EmailInUse:        http.StatusConflict,
	WeakPassword:      http.StatusUnprocessableEntity,
	DailyLimit:        http.StatusTooManyRequests,
	FeatureOff:        http.StatusForbidden,
	Unavailable:       http.StatusServiceUnavailable,
	Internal:          http.StatusInternalServerError,
}

var messageOf = map[Code]string{ // #nosec G101 -- user-facing error messages, not credentials
	Validation:        "Please correct the highlighted fields.",
	BadRequest:        "The request could not be read.",
	Unauthorized:      "Please sign in again.",
	Forbidden:         "You do not have access to this.",
	NotFound:          "This is no longer available.",
	Conflict:          "This was changed by another action. Please try again.",
	RateLimited:       "Please wait a moment and try again.",
	ChallengeRequired: "Too many requests from your network. Please wait, or confirm you are a person to continue.",
	InvalidCode:       "The code is wrong or has expired.",
	PlanRequired:      "An active plan is needed for this.",
	NumberNotVerified: "Please verify your WhatsApp number first.",
	FairUseExceeded:   "You have reached today's limit. It resets at midnight IST.",
	AlreadyTagged:     "You have already tagged this property.",
	NameMismatch:      "The name must match your account name.",
	AccountSuspended:  "Your account is suspended.",
	IntegrityFailed:   "This action is not available on this device.",
	PromoInvalid:      "This promo code cannot be used.",
	EmailInUse:        "This email already has an account.",
	WeakPassword:      "Please choose a stronger password.",
	DailyLimit:        "You have reached today's limit.",
	FeatureOff:        "This feature is not available right now.",
	Unavailable:       "This service is temporarily unavailable.",
	Internal:          "Something went wrong. Please try again.",
}

// CodeInfo describes one wire code.
type CodeInfo struct {
	Code    Code
	Status  int    // the HTTP status it is sent with
	Message string // the message used when the error gives none of its own
}

// Codes lists every wire code in alphabetical order. The API reference is
// written from it, so the reference cannot name a code the server does not
// send, or miss one.
func Codes() []CodeInfo {
	out := make([]CodeInfo, 0, len(statusOf))
	for c, status := range statusOf {
		out = append(out, CodeInfo{Code: c, Status: status, Message: messageOf[c]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Code < out[j].Code })
	return out
}

// Error is a safe, user-facing failure.
type Error struct {
	Code       Code
	Message    string
	Fields     map[string]string
	RetryAfter time.Duration
	// SwitchedOff marks an answer that is a decision and not a fault: the
	// service behind the route is not connected on this server, or is
	// switched off in Settings. The app gets the status and code of any
	// service that is unavailable. Monitoring counts the answer apart from
	// server errors, so that it raises no alert and takes nothing from the
	// error budget: a visitor asking a route of a service that is set aside
	// for later has not found a fault.
	SwitchedOff bool
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Message }

// Status is the HTTP status for the error's code.
func (e *Error) Status() int {
	if s, ok := statusOf[e.Code]; ok {
		return s
	}
	return http.StatusInternalServerError
}

// New makes an error with the default message for its code.
func New(code Code) *Error { return &Error{Code: code, Message: messageOf[code]} }

// Msg makes an error with a specific, user-safe message.
func Msg(code Code, message string) *Error { return &Error{Code: code, Message: message} }

// SwitchedOff is the answer of a route whose service is not connected on
// this server or is switched off: UNAVAILABLE, marked as a decision (see
// Error.SwitchedOff). Without a message it carries the code's own.
func SwitchedOff(message string) *Error {
	e := New(Unavailable)
	if message != "" {
		e.Message = message
	}
	e.SwitchedOff = true
	return e
}

// Fields makes a validation error naming each field and what is wrong with it.
func Fields(fields map[string]string) *Error {
	return &Error{Code: Validation, Message: messageOf[Validation], Fields: fields}
}

// Field is Fields for a single field.
func Field(name, problem string) *Error { return Fields(map[string]string{name: problem}) }

// Retry makes a rate-limit style error with Retry-After.
func Retry(code Code, after time.Duration) *Error {
	e := New(code)
	e.RetryAfter = after
	return e
}

// As returns the *Error inside err, or nil.
func As(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return nil
}

// Is reports whether err carries the given code.
func Is(err error, code Code) bool {
	e := As(err)
	return e != nil && e.Code == code
}
