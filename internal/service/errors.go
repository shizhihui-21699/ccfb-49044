package service

import "fmt"

// Error is a business/validation error carrying an HTTP status hint.
type Error struct {
	Status  int    // suggested HTTP status
	Code    string // stable machine-readable code
	Message string // human-readable detail
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Code, e.Message) }

func newError(status int, code, msg string, args ...any) error {
	return &Error{Status: status, Code: code, Message: fmt.Sprintf(msg, args...)}
}

// Common error codes.
const (
	CodeValidation    = "VALIDATION_ERROR"
	CodeConflict      = "CONFLICT"
	CodeNotFound      = "NOT_FOUND"
	CodeImmutable     = "IMMUTABLE"
	CodeNoInventory   = "NO_INVENTORY"
	CodeBlindBroken   = "BLIND_BROKEN"
	CodeStudyNotReady = "STUDY_NOT_READY"
)

func errValidation(format string, args ...any) error {
	return newError(400, CodeValidation, format, args...)
}

func errConflict(format string, args ...any) error {
	return newError(409, CodeConflict, format, args...)
}

func errNotFound(format string, args ...any) error {
	return newError(404, CodeNotFound, format, args...)
}

func errNoInventory(format string, args ...any) error {
	return newError(409, CodeNoInventory, format, args...)
}
