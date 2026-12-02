package board

import (
	"errors"
	"fmt"
)

// Code is a machine-readable error category shared by the CLI and Core.
type Code string

const (
	InvalidArgument Code = "INVALID_ARGUMENT"
	Unauthorized    Code = "UNAUTHORIZED"
	StaleEpoch      Code = "STALE_EPOCH"
	StaleEvidence   Code = "STALE_EVIDENCE"
	StaleBase       Code = "STALE_BASE"
	LockTimeout     Code = "LOCK_TIMEOUT"
	StateConflict   Code = "STATE_CONFLICT"
	IOError         Code = "IO_ERROR"
	BoardCorrupt    Code = "BOARD_CORRUPT"
)

type Error struct {
	Code Code
	Msg  string
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Msg }

func errf(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// CodeOf returns the board error code of err, or IO_ERROR for foreign errors.
func CodeOf(err error) Code {
	var be *Error
	if errors.As(err, &be) {
		return be.Code
	}
	return IOError
}
