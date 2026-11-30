package process

import (
	"testing"

	"github.com/quasidock/quasidock/internal/win32"
)

func TestContainerMitigationOptions(t *testing.T) {
	const supported = win32.MitigationDEP | win32.MitigationForceRelocate | win32.MitigationNoRemoteImages
	const cfgPartial = uint64(2 << 40) // CFG_ALWAYS_OFF
	if got := containerMitigations(supported|cfgPartial, false); got != supported {
		t.Fatalf("partial CFG support selected a policy: %#x", got)
	}

	const full = supported | win32.MitigationCFGExportSuppression
	if got := containerMitigations(full, false); got != full {
		t.Fatalf("container policies = %#x, want %#x", got, full)
	}
	if got, want := containerMitigations(full, true), full&^win32.MitigationForceRelocate; got != want {
		t.Fatalf("AppContainer policies = %#x, want %#x", got, want)
	}
}
