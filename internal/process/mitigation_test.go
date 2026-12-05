package process

import (
	"testing"

	"github.com/quasidock/quasidock/internal/win32"
)

func TestContainerMitigationOptions(t *testing.T) {
	const supported = win32.MitigationDEP | win32.MitigationForceRelocate | win32.MitigationHighEntropyASLR | win32.MitigationNoRemoteImages
	const cfgPartial = uint64(2 << 40) // CFG_ALWAYS_OFF
	if got := containerMitigations(supported|cfgPartial, ContainerMitigationOptions{ForceRelocate: true, HighEntropyASLR: true}); got != supported {
		t.Fatalf("partial CFG support selected a policy: %#x", got)
	}

	const full = supported | win32.MitigationCFGExportSuppression
	if got := containerMitigations(full, ContainerMitigationOptions{ForceRelocate: true, HighEntropyASLR: true}); got != full {
		t.Fatalf("container policies = %#x, want %#x", got, full)
	}
	unforced := full &^ win32.MitigationForceRelocate
	for _, appContainer := range []bool{false, true} {
		if got := containerMitigations(full, ContainerMitigationOptions{AppContainer: appContainer, ForceRelocate: false, HighEntropyASLR: true}); got != unforced {
			t.Fatalf("opted-out ForceRelocate policies (AppContainer %v) = %#x, want %#x", appContainer, got, unforced)
		}
	}
	if got := containerMitigations(full, ContainerMitigationOptions{AppContainer: true, ForceRelocate: true, HighEntropyASLR: true}); got != unforced {
		t.Fatalf("AppContainer policies = %#x, want %#x", got, unforced)
	}

	noHighEntropy := full &^ win32.MitigationHighEntropyASLR
	if got := containerMitigations(full, ContainerMitigationOptions{ForceRelocate: true, HighEntropyASLR: false}); got != noHighEntropy {
		t.Fatalf("opted-out HighEntropyASLR policies = %#x, want %#x", got, noHighEntropy)
	}
	noBoth := unforced &^ win32.MitigationHighEntropyASLR
	if got := containerMitigations(full, ContainerMitigationOptions{ForceRelocate: false, HighEntropyASLR: false}); got != noBoth {
		t.Fatalf("opted-out both policies = %#x, want %#x", got, noBoth)
	}
	for _, forceRelocate := range []bool{false, true} {
		if got := containerMitigations(full, ContainerMitigationOptions{AppContainer: true, ForceRelocate: forceRelocate, HighEntropyASLR: false}); got != unforced {
			t.Fatalf("AppContainer policies (forceRelocate %v, highEntropyASLR false) = %#x, want %#x", forceRelocate, got, unforced)
		}
	}
}
