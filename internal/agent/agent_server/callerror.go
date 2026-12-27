// SPDX-License-Identifier: Apache-2.0

package agent_server

import "fmt"

// CallCode classifies a CallError. Names and values are the canonical ones of
// gRPC, so that the gRPC server answers them unchanged.
type CallCode uint32

const (
	CodeInvalidArgument    CallCode = 3
	CodePermissionDenied   CallCode = 7
	CodeFailedPrecondition CallCode = 9
	CodeUnimplemented      CallCode = 12
	CodeInternal           CallCode = 13
)

func (c CallCode) String() string {
	switch c {
	case CodeInvalidArgument:
		return "InvalidArgument"
	case CodePermissionDenied:
		return "PermissionDenied"
	case CodeFailedPrecondition:
		return "FailedPrecondition"
	case CodeUnimplemented:
		return "Unimplemented"
	case CodeInternal:
		return "Internal"
	}
	return fmt.Sprintf("Code(%d)", uint32(c))
}

// CallError is a request that was refused or failed as a whole. The outcome of
// a request that ran is in its response's status instead.
type CallError struct {
	Code    CallCode
	Message string
}

// Error has the text of the gRPC status it replaced: the switchlet writes it
// into the SwitchConfig's Configured condition.
func (e *CallError) Error() string {
	return fmt.Sprintf("rpc error: code = %s desc = %s", e.Code, e.Message)
}

func callError(code CallCode, message string) error {
	return &CallError{Code: code, Message: message}
}
