package process

import (
	"testing"

	"github.com/quasidock/quasidock/internal/win32"
)

func TestContainerMitigationOptions(t *testing.T) {
	const supported = win32.MitigationDEP | win32.MitigationForceRelocate | win32.MitigationNoRemoteImages
	const cfgPartial = uint64(2 << 40) // CFG_ALWAYS_OFF
	if got := containerMitigations(supported|cfgPartial, false, true); got != supported {
		t.Fatalf("partial CFG support selected a policy: %#x", got)
	}

	const full = supported | win32.MitigationCFGExportSuppression
	if got := containerMitigations(full, false, true); got != full {
		t.Fatalf("container policies = %#x, want %#x", got, full)
	}
	unforced := full &^ win32.MitigationForceRelocate
	for _, appContainer := range []bool{false, true} {
		if got := containerMitigations(full, appContainer, false); got != unforced {
			t.Fatalf("opted-out policies (AppContainer %v) = %#x, want %#x", appContainer, got, unforced)
		}
	}
	if got := containerMitigations(full, true, true); got != unforced {
		t.Fatalf("AppContainer policies = %#x, want %#x", got, unforced)
	}
}
