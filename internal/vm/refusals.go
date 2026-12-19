package vm

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Typed refusal codes defined in ADR-124 and desktop-client-and-local-vm-design.md §7.
const (
	RefusalVMHostUnsupported            = "VMHostUnsupported"
	RefusalVMMemoryInsufficient         = "VMMemoryInsufficient"
	RefusalKagentConfigIncomplete       = "KagentConfigIncomplete"
	RefusalHostDiskInsufficient         = "HostDiskInsufficient"
	RefusalLimaHomePathTooLong          = "LimaHomePathTooLong"
	RefusalLimaGlobalConfigPresent      = "LimaGlobalConfigPresent"
	RefusalVMDriverFieldUnsupported     = "VMDriverFieldUnsupported"
	RefusalLimaWarningEmitted           = "LimaWarningEmitted"
	RefusalImageDigestMissing           = "ImageDigestMissing"
	RefusalImageDigestMismatch          = "ImageDigestMismatch"
	RefusalVMConfigDrift                = "VMConfigDrift"
	RefusalWSLSizingUnsupported         = "WSLSizingUnsupported"
	RefusalWSLBaseImageUpgradeUnsupported = "WSLBaseImageUpgradeUnsupported"
	RefusalGuestPayloadDigestMismatch   = "GuestPayloadDigestMismatch"
	RefusalGuestInitUnsupported         = "GuestInitUnsupported"
	RefusalPortForwardUnreachable       = "PortForwardUnreachable"
	RefusalSSHConfigConflict            = "SSHConfigConflict"
	RefusalGuestKernelUnsupported       = "GuestKernelUnsupported"
	RefusalClusterSubstrateNotReady     = "ClusterSubstrateNotReady"
	RefusalSandboxRuntimeProbeFailed    = "SandboxRuntimeProbeFailed"
	RefusalGuestImageMissing            = "GuestImageMissing"
	RefusalBundleAgentsNotReady         = "BundleAgentsNotReady"
	RefusalEphemeralJobsNotDeclared     = "EphemeralJobsNotDeclared"
	RefusalEphemeralJobsNotDelivered    = "EphemeralJobsNotDelivered"
)

// RefusalError is a hard-fail, typed refusal returned by kakt vm operations.
type RefusalError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Cause   error  `json:"-"`
}

func (e *RefusalError) Error() string {
	if e == nil {
		return ""
	}
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s (%v)", e.Code, e.Message, e.Cause)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

func (e *RefusalError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

func (e *RefusalError) MarshalJSON() ([]byte, error) {
	type payload struct {
		Error   string `json:"error"`
		Code    string `json:"code"`
		Message string `json:"message"`
		Cause   string `json:"cause,omitempty"`
	}
	out := payload{
		Error:   e.Error(),
		Code:    e.Code,
		Message: e.Message,
	}
	if e.Cause != nil {
		out.Cause = e.Cause.Error()
	}
	return json.Marshal(out)
}

// NewRefusal constructs a typed RefusalError.
func NewRefusal(code, message string) error {
	return &RefusalError{Code: code, Message: message}
}

// WrapRefusal constructs a typed RefusalError wrapping cause.
func WrapRefusal(code, message string, cause error) error {
	return &RefusalError{Code: code, Message: message, Cause: cause}
}

// RefusalCode returns the typed refusal code if err (or any wrapped error) is a RefusalError.
func RefusalCode(err error) string {
	var re *RefusalError
	if errors.As(err, &re) {
		return re.Code
	}
	return ""
}
