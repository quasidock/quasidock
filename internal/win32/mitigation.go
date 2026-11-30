package win32

import (
	"errors"
	"fmt"
	"sync"
	"syscall"
	"unsafe"
)

// ProcessMitigationPolicy is a PROCESS_MITIGATION_POLICY information class.
type ProcessMitigationPolicy uint32

const (
	ProcessASLRPolicy                  ProcessMitigationPolicy = 1
	ProcessDynamicCodePolicy           ProcessMitigationPolicy = 2
	ProcessSystemCallDisablePolicy     ProcessMitigationPolicy = 4
	processMitigationOptionsMask       ProcessMitigationPolicy = 5
	ProcessExtensionPointDisablePolicy ProcessMitigationPolicy = 6
	ProcessControlFlowGuardPolicy      ProcessMitigationPolicy = 7
	ProcessSignaturePolicy             ProcessMitigationPolicy = 8
	ProcessFontDisablePolicy           ProcessMitigationPolicy = 9
	ProcessImageLoadPolicy             ProcessMitigationPolicy = 10
	ProcessChildProcessPolicy          ProcessMitigationPolicy = 13
)

const (
	PROC_THREAD_ATTRIBUTE_MITIGATION_POLICY uintptr = 0x00020007

	MitigationDEP                    uint64 = 1
	MitigationForceRelocate          uint64 = 1 << 8
	MitigationHeapTerminate          uint64 = 1 << 12
	MitigationBottomUpASLR           uint64 = 1 << 16
	MitigationHighEntropyASLR        uint64 = 1 << 20
	MitigationDisableExtensionPoints uint64 = 1 << 32
	MitigationCFGExportSuppression   uint64 = 3 << 40
	MitigationNoRemoteImages         uint64 = 1 << 52
	MitigationPolicy2DisableFSCTL    uint64 = 1 << 56
)

var (
	procGetProcessMitigationPolicy = modKernel32.NewProc("GetProcessMitigationPolicy")
	procSetProcessMitigationPolicy = modKernel32.NewProc("SetProcessMitigationPolicy")
	supportedProcessMitigations    = sync.OnceValues(querySupportedProcessMitigations)
)

var mitigationPolicyNames = [...]string{
	ProcessASLRPolicy:                  "ASLR",
	ProcessDynamicCodePolicy:           "dynamic code",
	ProcessSystemCallDisablePolicy:     "system call disable",
	processMitigationOptionsMask:       "supported options mask",
	ProcessExtensionPointDisablePolicy: "extension point disable",
	ProcessControlFlowGuardPolicy:      "control flow guard",
	ProcessSignaturePolicy:             "binary signature",
	ProcessFontDisablePolicy:           "font disable",
	ProcessImageLoadPolicy:             "image load",
	ProcessChildProcessPolicy:          "child process",
}

func (p ProcessMitigationPolicy) String() string {
	if p < ProcessMitigationPolicy(len(mitigationPolicyNames)) && mitigationPolicyNames[p] != "" {
		return mitigationPolicyNames[p]
	}
	return fmt.Sprintf("information class %d", uint32(p))
}

// MitigationError identifies the policy involved in a failed Windows call.
type MitigationError struct {
	Policy ProcessMitigationPolicy
	Err    error
}

func (e *MitigationError) Error() string {
	return fmt.Sprintf("process mitigation %s: %v", e.Policy, e.Err)
}

func (e *MitigationError) Unwrap() error { return e.Err }

func getProcessMitigation(process HANDLE, policy ProcessMitigationPolicy, value unsafe.Pointer, size uintptr) error {
	ok, _, err := procGetProcessMitigationPolicy.Call(process, uintptr(policy), uintptr(value), size)
	if ok == 0 {
		return &MitigationError{Policy: policy, Err: err}
	}
	return nil
}

func querySupportedProcessMitigations() ([2]uint64, error) {
	var masks [2]uint64
	current := GetCurrentProcess()
	err := getProcessMitigation(current, processMitigationOptionsMask, unsafe.Pointer(&masks), unsafe.Sizeof(masks))
	if errors.Is(err, syscall.Errno(87)) { // ERROR_INVALID_PARAMETER, older mask size
		var base uint64
		err = getProcessMitigation(current, processMitigationOptionsMask, unsafe.Pointer(&base), unsafe.Sizeof(base))
		return [2]uint64{base}, err
	}
	return masks, err
}

func SupportedProcessMitigations() ([2]uint64, error) {
	return supportedProcessMitigations()
}

// ProcessMitigationFlags queries a policy whose Windows structure is a DWORD.
func ProcessMitigationFlags(process HANDLE, policy ProcessMitigationPolicy) (uint32, error) {
	var flags uint32
	err := getProcessMitigation(process, policy, unsafe.Pointer(&flags), unsafe.Sizeof(flags))
	return flags, err
}

func SetProcessMitigationFlags(policy ProcessMitigationPolicy, flags uint32) error {
	ok, _, err := procSetProcessMitigationPolicy.Call(uintptr(policy), uintptr(unsafe.Pointer(&flags)), unsafe.Sizeof(flags))
	if ok == 0 {
		return &MitigationError{Policy: policy, Err: err}
	}
	return nil
}

func (l *ProcThreadAttributeList) SetMitigations(mask uint64) error {
	value := new(uint64)
	*value = mask
	l.keepAlive = append(l.keepAlive, value)
	ok, _, err := procUpdateProcThreadAttribute.Call(
		uintptr(unsafe.Pointer(&l.buf[0])), 0, PROC_THREAD_ATTRIBUTE_MITIGATION_POLICY,
		uintptr(unsafe.Pointer(value)), unsafe.Sizeof(*value), 0, 0,
	)
	if ok == 0 {
		return fmt.Errorf("UpdateProcThreadAttribute(MITIGATION_POLICY): %w", err)
	}
	return nil
}
