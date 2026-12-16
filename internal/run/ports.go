package run

import (
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/win32"
)

// Monitor the owned process handle rather than a reusable PID. A completed
// monitor cannot alter a replacement run's endpoints. The supervisor lives as
// long as the container, so block on the handle instead of polling it.
func monitorPortRelay(ctx *context.Context, rec *store.ContainerRecord, relay, primary win32.HANDLE, direct map[string][]store.PortBinding, note func(string, ...any)) func() {
	stop, err := win32.CreateEvent("", true, false)
	if err != nil {
		note("note: cannot monitor the port relay for %s: %v", rec.ShortID(), err)
		return func() {}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if win32.WaitForMultipleObjects([]win32.HANDLE{stop, relay}, false, win32.INFINITE) != win32.WAIT_OBJECT_0+1 {
			return
		}
		changed := false
		_, _ = ctx.Store.UpdateContainer(rec.ID, func(c *store.ContainerRecord) error {
			if c.State.RunID == rec.State.RunID && c.State.Running && c.NetworkSettings != nil {
				c.NetworkSettings.Ports = direct
				changed = true
			}
			return nil
		})
		if changed && win32.WaitForSingleObject(primary, 0) == win32.WAIT_TIMEOUT {
			note("note: port relay exited; forwarded ports are no longer published for %s", rec.ShortID())
		}
	}()
	return func() {
		win32.SetEvent(stop)
		<-done
		win32.CloseHandle(stop)
	}
}
