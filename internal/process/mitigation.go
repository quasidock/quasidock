package process

import (
	"errors"
	"syscall"

	"github.com/quasidock/quasidock/internal/win32"
)

// ContainerMitigationOptions selects optional container creation mitigations.
type ContainerMitigationOptions struct {
	AppContainer    bool
	ForceRelocate   bool
	HighEntropyASLR bool
}

// ContainerMitigations returns the creation policy for a payload or exec.
// ForceRelocate and HighEntropyASLR opt-outs apply under soft and low;
// AppContainers keep Windows' native ASLR policies.
func ContainerMitigations(opts ContainerMitigationOptions) (uint64, error) {
	supported, err := win32.SupportedProcessMitigations()
	if err != nil {
		return 0, err
	}
	return containerMitigations(supported[0], opts), nil
}

func containerMitigations(supported uint64, opts ContainerMitigationOptions) uint64 {
	mask := win32.MitigationDEP | win32.MitigationHeapTerminate |
		win32.MitigationBottomUpASLR |
		win32.MitigationDisableExtensionPoints | win32.MitigationNoRemoteImages
	if opts.AppContainer || opts.HighEntropyASLR {
		mask |= win32.MitigationHighEntropyASLR
	}
	if !opts.AppContainer && opts.ForceRelocate {
		// Let Windows choose its stricter relocation setting for AppContainers.
		mask |= win32.MitigationForceRelocate
	}
	// CFG uses a two-bit selector. A partial match could select "always off".
	if supported&win32.MitigationCFGExportSuppression == win32.MitigationCFGExportSuppression {
		mask |= win32.MitigationCFGExportSuppression
	}
	return mask & supported
}

// HardenSelf applies process-local policies. The relay may also take on
// inheritable restrictions because it never starts another process.
func HardenSelf(relay bool) error {
	for _, p := range [...]struct {
		policy win32.ProcessMitigationPolicy
		flags  uint32
	}{
		{win32.ProcessExtensionPointDisablePolicy, 1}, // DisableExtensionPoints
		{win32.ProcessASLRPolicy, 1 << 1},             // EnableForceRelocateImages
		{win32.ProcessFontDisablePolicy, 1},           // DisableNonSystemFonts
		{win32.ProcessDynamicCodePolicy, 1},           // ProhibitDynamicCode
		{win32.ProcessSignaturePolicy, 1},             // MicrosoftSignedOnly
	} {
		if err := addMitigationFlags(p.policy, p.flags); err != nil {
			return err
		}
	}
	if !relay {
		return nil
	}

	supported, err := win32.SupportedProcessMitigations()
	if err != nil {
		return err
	}
	systemCalls := uint32(1) // DisallowWin32kSystemCalls
	if supported[1]&win32.MitigationPolicy2DisableFSCTL != 0 {
		systemCalls |= 1 << 2 // DisallowFsctlSystemCalls
	}
	if err := addMitigationFlags(win32.ProcessSystemCallDisablePolicy, systemCalls); err != nil {
		return err
	}
	if err := addMitigationFlags(win32.ProcessImageLoadPolicy, 0x7); err != nil { // NoRemoteImages | NoLowMandatoryLabelImages | PreferSystem32Images
		return err
	}
	return addMitigationFlags(win32.ProcessChildProcessPolicy, 1) // NoChildProcessCreation
}

func addMitigationFlags(policy win32.ProcessMitigationPolicy, required uint32) error {
	current, err := win32.ProcessMitigationFlags(win32.GetCurrentProcess(), policy)
	if err != nil || current&required == required {
		return err
	}
	return win32.SetProcessMitigationFlags(policy, current|required)
}

const mitigationStartupExit = 0x51000000

// MitigationStartupExitCode carries a policy and Win32 error to the parent
// when the binary exits before its usual startup or log protocol is ready.
func MitigationStartupExitCode(err error) uint32 {
	var policy *win32.MitigationError
	var errno syscall.Errno
	if !errors.As(err, &policy) || !errors.As(err, &errno) || errno > 0xFFFF {
		return 1
	}
	return mitigationStartupExit | uint32(policy.Policy)<<16 | uint32(errno)
}

func MitigationStartupError(code uint32) error {
	if code>>24 != mitigationStartupExit>>24 {
		return nil
	}
	return &win32.MitigationError{
		Policy: win32.ProcessMitigationPolicy((code >> 16) & 0xFF),
		Err:    syscall.Errno(code & 0xFFFF),
	}
}
