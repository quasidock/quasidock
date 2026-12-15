package store

import (
	"testing"
	"time"
)

func TestEventWatcherNotifiesAppendAndCompaction(t *testing.T) {
	st, err := Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	w, err := st.StartEventWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	ch1, unsub1 := w.Subscribe()
	defer unsub1()
	ch2, unsub2 := w.Subscribe()

	drain := func(ch <-chan struct{}) {
		for {
			select {
			case <-ch:
			default:
				return
			}
		}
	}
	awaitNotify := func(name string, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %s event notification", name)
		}
	}

	// First event creates events.json via rewriteEventJournal.
	if err := st.AppendEvent(Event{Type: "container", Action: "create"}); err != nil {
		t.Fatal(err)
	}
	awaitNotify("sub1 initial rewrite", ch1)
	awaitNotify("sub2 initial rewrite", ch2)
	drain(ch1)
	drain(ch2)

	// Unsubscribe sub2 and ensure sub1 still wakes on in-place append.
	unsub2()
	if err := st.AppendEvent(Event{Type: "container", Action: "start"}); err != nil {
		t.Fatal(err)
	}
	awaitNotify("sub1 in-place append", ch1)
	select {
	case <-ch2:
		t.Fatal("unsubscribed channel received notification")
	case <-time.After(50 * time.Millisecond):
	}
	drain(ch1)

	// Push past eventCompactionLimit to trigger atomic compaction rename.
	for range eventCompactionLimit + 2 {
		if err := st.AppendEvent(Event{Type: "container", Action: "exec_create"}); err != nil {
			t.Fatal(err)
		}
	}
	awaitNotify("sub1 compaction rename", ch1)
}
