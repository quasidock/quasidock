package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func eventActions(t *testing.T, st *Store) []string {
	t.Helper()
	snapshot, err := st.ReadEventSnapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, entry := range snapshot.Events {
		actions = append(actions, entry.Event.Action)
	}
	return actions
}

func TestEventJournalConcurrentProcesses(t *testing.T) {
	if root := os.Getenv("QUASIDOCK_TEST_EVENT_WRITER"); root != "" {
		st, err := Open(root, false, "")
		if err != nil {
			t.Fatal(err)
		}
		for i := range 12 {
			if err := st.AppendEvent(Event{Type: "container", Action: "create", Actor: EventActor{ID: fmt.Sprintf("%d-%d", os.Getpid(), i)}}); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	st, err := Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan error, 3)
	for range 3 {
		cmd := exec.CommandContext(ctx, executable, "-test.run=^TestEventJournalConcurrentProcesses$")
		cmd.Env = append(os.Environ(), "QUASIDOCK_TEST_EVENT_WRITER="+st.Root)
		var output bytes.Buffer
		cmd.Stdout, cmd.Stderr = &output, &output
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		go func() {
			err := cmd.Wait()
			if err != nil {
				err = fmt.Errorf("writer: %w: %s", err, output.String())
			}
			done <- err
		}()
	}
	var last uint64
	finished := 0
	for finished < 3 {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			finished++
		case <-time.After(5 * time.Millisecond):
			snapshot, err := st.ReadEventSnapshot(ctx)
			if err != nil || snapshot.LastSequence < last {
				t.Fatalf("non-atomic publication: %+v %v", snapshot, err)
			}
			last = snapshot.LastSequence
		}
	}
	snapshot, err := st.ReadEventSnapshot(ctx)
	if err != nil || snapshot.LastSequence != 36 || len(snapshot.Events) != 36 {
		t.Fatalf("lost concurrent events: %+v %v", snapshot, err)
	}
	ids := make(map[string]bool)
	for _, entry := range snapshot.Events {
		if ids[entry.Event.Actor.ID] {
			t.Fatalf("duplicate event: %+v", entry)
		}
		ids[entry.Event.Actor.ID] = true
	}
}

func TestEventJournalRetentionAndReopen(t *testing.T) {
	st, err := Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	for i := range EventHistoryLimit + 7 {
		if err := st.AppendEvent(Event{Type: "container", Action: strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}
	reopened, err := Open(st.Root, false, "")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := reopened.ReadEventSnapshot(context.Background())
	if err != nil || snapshot.LastSequence != EventHistoryLimit+7 || len(snapshot.Events) != EventHistoryLimit {
		t.Fatalf("retention: %+v %v", snapshot, err)
	}
	if snapshot.Events[0].Sequence != 8 || snapshot.Events[0].Event.Action != "7" {
		t.Fatalf("wrong retained boundary: %+v", snapshot.Events[0])
	}
	for _, entry := range snapshot.Events {
		event := entry.Event
		if event.Time != time.Unix(0, event.TimeNano).Unix() || event.TimeNano < before.UnixNano() || event.TimeNano > time.Now().UnixNano() {
			t.Fatalf("bad timestamp: %+v", event)
		}
	}
}

func eventJournalLines(t *testing.T, st *Store) []string {
	t.Helper()
	data, err := os.ReadFile(st.Path("events.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasSuffix(data, []byte("\n")) {
		t.Fatalf("journal does not end with a complete line: %q", data[max(0, len(data)-40):])
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func TestEventJournalAppendsInPlaceAndCompacts(t *testing.T) {
	st, err := Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	for i := range eventCompactionLimit {
		if err := st.AppendEvent(Event{Type: "container", Action: strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}
	lines := eventJournalLines(t, st)
	if len(lines) != 1+eventCompactionLimit || lines[0]+"\n" != eventJournalHeader {
		t.Fatalf("journal compacted early: %d lines, header %q", len(lines), lines[0])
	}
	snapshot, err := st.ReadEventSnapshot(context.Background())
	if err != nil || snapshot.LastSequence != eventCompactionLimit || len(snapshot.Events) != EventHistoryLimit ||
		snapshot.Events[0].Sequence != eventCompactionLimit-EventHistoryLimit+1 {
		t.Fatalf("uncompacted window: last %d, %d events %v", snapshot.LastSequence, len(snapshot.Events), err)
	}
	for i := range 3 {
		if err := st.AppendEvent(Event{Type: "container", Action: "after-" + strconv.Itoa(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if lines := eventJournalLines(t, st); len(lines) != 1+EventHistoryLimit+2 {
		t.Fatalf("compaction kept %d lines", len(lines))
	}
	reopened, err := Open(st.Root, false, "")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err = reopened.ReadEventSnapshot(context.Background())
	if err != nil || snapshot.LastSequence != eventCompactionLimit+3 || len(snapshot.Events) != EventHistoryLimit {
		t.Fatalf("compacted window: %+v %v", snapshot.LastSequence, err)
	}
	if first := snapshot.Events[0]; first.Sequence != eventCompactionLimit+3-EventHistoryLimit+1 || first.Event.Action != strconv.Itoa(eventCompactionLimit+3-EventHistoryLimit) {
		t.Fatalf("wrong retained boundary: %+v", first)
	}
	if last := snapshot.Events[len(snapshot.Events)-1]; last.Event.Action != "after-2" {
		t.Fatalf("wrong newest event: %+v", last)
	}
}

func TestEventJournalConvertsLegacyJournal(t *testing.T) {
	st, err := Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	legacy := `{"version":1,"lastSequence":2,"events":[` +
		`{"sequence":1,"event":{"Type":"container","Action":"create","Actor":{"ID":"a","Attributes":{"name":"x"}},"scope":"local","time":1,"timeNano":1000000000}},` +
		`{"sequence":2,"event":{"Type":"container","Action":"start","Actor":{"ID":"a","Attributes":null},"scope":"local","time":2,"timeNano":2000000000}}]}`
	if err := os.WriteFile(st.Path("events.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := eventActions(t, st); !reflect.DeepEqual(got, []string{"create", "start"}) {
		t.Fatalf("legacy read: %v", got)
	}
	if err := st.AppendEvent(Event{Type: "container", Action: "die"}); err != nil {
		t.Fatal(err)
	}
	if lines := eventJournalLines(t, st); len(lines) != 4 || lines[0]+"\n" != eventJournalHeader {
		t.Fatalf("legacy journal not converted: %q", lines)
	}
	snapshot, err := st.ReadEventSnapshot(context.Background())
	if err != nil || snapshot.LastSequence != 3 || len(snapshot.Events) != 3 {
		t.Fatalf("converted journal: %+v %v", snapshot, err)
	}
	if first := snapshot.Events[0].Event; first.Actor.Attributes["name"] != "x" || first.TimeNano != 1000000000 {
		t.Fatalf("conversion lost event data: %+v", first)
	}
	if got := eventActions(t, st); !reflect.DeepEqual(got, []string{"create", "start", "die"}) {
		t.Fatalf("converted actions: %v", got)
	}
}

func TestEventJournalRecoversUnterminatedTail(t *testing.T) {
	st, err := Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"first", "second"} {
		if err := st.AppendEvent(Event{Action: action}); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.OpenFile(st.Path("events.json"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(`{"sequence":3,"event":{"Act`)
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
	if got := eventActions(t, st); !reflect.DeepEqual(got, []string{"first", "second"}) {
		t.Fatalf("reader did not ignore the torn tail: %v", got)
	}
	if err := st.AppendEvent(Event{Action: "third"}); err != nil {
		t.Fatal(err)
	}
	if lines := eventJournalLines(t, st); len(lines) != 4 {
		t.Fatalf("torn tail not truncated: %q", lines)
	}
	snapshot, err := st.ReadEventSnapshot(context.Background())
	if err != nil || snapshot.LastSequence != 3 || snapshot.Events[2].Event.Action != "third" {
		t.Fatalf("after recovery: %+v %v", snapshot, err)
	}
}

func TestEventJournalCompactionRefusesCorruptHistory(t *testing.T) {
	st, err := Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	data.WriteString(eventJournalHeader)
	for seq := uint64(1); seq <= eventCompactionLimit; seq++ {
		if seq == 100 {
			data.WriteString(`{"sequence":100,"event":nope}` + "\n")
			continue
		}
		fmt.Fprintf(&data, `{"sequence":%d,"event":{"Action":"%d"}}`+"\n", seq, seq)
	}
	if err := os.WriteFile(st.Path("events.json"), data.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	// The damaged entry lies outside the retained window, which stays readable.
	if snapshot, err := st.ReadEventSnapshot(context.Background()); err != nil || snapshot.LastSequence != eventCompactionLimit {
		t.Fatalf("retained window: %v", err)
	}
	if err := st.AppendEvent(Event{Action: "next"}); err == nil {
		t.Fatal("compaction discarded a corrupt journal")
	}
	preserved, err := os.ReadFile(st.Path("events.json"))
	if err != nil || !bytes.Equal(preserved, data.Bytes()) {
		t.Fatalf("corrupt journal modified: %v", err)
	}
}

func TestEventJournalWriterWaitsForContention(t *testing.T) {
	st, err := Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	lock, err := OpenLock(st.Path("events.lock"), true, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if lock != nil {
			lock.Release()
		}
	}()
	done := make(chan error, 1)
	go func() { done <- st.AppendEvent(Event{Type: "container", Action: "create"}) }()
	select {
	case err := <-done:
		t.Fatalf("writer abandoned temporary contention: %v", err)
	case <-time.After(1200 * time.Millisecond):
	}
	lock.Release()
	lock = nil
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := eventActions(t, st); !reflect.DeepEqual(got, []string{"create"}) {
		t.Fatalf("lost event after contention: %v", got)
	}
}

func TestEventJournalFailures(t *testing.T) {
	for _, data := range []string{
		"{", `{"version":99}`, `{"version":1,"lastSequence":1,"events":[]}`, `{"version":1,"lastSequence":1,"events":[{"sequence":2}]}`,
		`{"version":2}`, "{\"version\":2}\n\n", "{\"version\":2}\n{\n", "{\"version\":2}\n{\"sequence\":2,\"event\":{}}\n",
		"{\"version\":2}\n{\"sequence\":1,\"event\":{}}\n{\"sequence\":3,\"event\":{}}\n",
	} {
		t.Run(data, func(t *testing.T) {
			st, err := Open(t.TempDir(), false, "")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(st.Path("events.json"), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			var warnings bytes.Buffer
			st.EventWarnings = &warnings
			if _, err := st.ReadEventSnapshot(context.Background()); err == nil {
				t.Fatal("accepted corrupt journal")
			}
			if err := st.AppendEvent(Event{}); err == nil {
				t.Fatal("overwrote corrupt journal")
			}
			rec, err := st.CreateContainer("still-created", ContainerRecord{})
			if err != nil {
				t.Fatalf("journal failure blocked creation: %v", err)
			}
			if err := st.RemoveContainer(rec.ID); err != nil {
				t.Fatalf("journal failure blocked removal: %v", err)
			}
			if !strings.Contains(warnings.String(), "recording container create") || !strings.Contains(warnings.String(), "recording container destroy") {
				t.Fatalf("missing warnings: %s", warnings.String())
			}
			preserved, err := os.ReadFile(st.Path("events.json"))
			if err != nil || string(preserved) != data {
				t.Fatalf("corrupt journal modified: %q %v", preserved, err)
			}
		})
	}
	t.Run("cancellable reader and bounded writer", func(t *testing.T) {
		st, err := Open(t.TempDir(), false, "")
		if err != nil {
			t.Fatal(err)
		}
		lock, err := OpenLock(st.Path("events.lock"), true, true)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Release()
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(30*time.Millisecond, cancel)
		if _, err := st.ReadEventSnapshot(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("reader did not cancel: %v", err)
		}
		started := time.Now()
		if err := st.AppendEvent(Event{}); !errors.Is(err, context.DeadlineExceeded) || time.Since(started) > eventWriteLockTimeout+2*time.Second {
			t.Fatalf("writer did not time out: %v (%v)", err, time.Since(started))
		}
	})
}

func TestContainerEventTransitions(t *testing.T) {
	st, err := Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	rec, err := st.CreateContainer("transitions", ContainerRecord{ImageRef: "example:1", Image: "sha256:abc", State: ContainerState{RunID: "run"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"running", "paused", "paused", "running", "exited", "exited"} {
		_, err := st.UpdateContainer(rec.ID, func(c *ContainerRecord) error {
			c.State.Status = status
			c.State.Running = status != "exited"
			c.State.Paused = status == "paused"
			c.State.Launched = true
			c.State.ExitCode = 37
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := st.RemoveContainer(rec.ID); err != nil {
		t.Fatal(err)
	}
	want := []string{"create", "start", "pause", "unpause", "die", "destroy"}
	if got := eventActions(t, st); !reflect.DeepEqual(got, want) {
		t.Fatalf("transitions: %v, want %v", got, want)
	}
	snapshot, _ := st.ReadEventSnapshot(context.Background())
	for _, entry := range snapshot.Events {
		attrs := entry.Event.Actor.Attributes
		if entry.Event.Actor.ID != rec.ID || attrs["name"] != "transitions" || attrs["imageID"] != rec.Image || attrs["runID"] != "run" {
			t.Fatalf("lost actor metadata: %+v", entry)
		}
		if entry.Event.Action == "die" && attrs["exitCode"] != "37" {
			t.Fatalf("lost exit code: %+v", entry)
		}
	}
}

func TestContainerEventReconciliationAndPrune(t *testing.T) {
	for _, autoRemove := range []bool{false, true} {
		t.Run(strconv.FormatBool(autoRemove), func(t *testing.T) {
			st, err := Open(t.TempDir(), false, "")
			if err != nil {
				t.Fatal(err)
			}
			rec, err := st.CreateContainer("abandoned", ContainerRecord{
				HostConfig: ContainerHostConfig{AutoRemove: autoRemove},
				State:      ContainerState{Status: "paused", Running: true, Paused: true, Launched: true, RunID: "abandoned-run"},
			})
			if err != nil {
				t.Fatal(err)
			}
			for range 2 {
				_, err := st.ReadContainer(rec.ID)
				if autoRemove && !errors.Is(err, ErrContainerNotFound) || !autoRemove && err != nil {
					t.Fatal(err)
				}
			}
			want := []string{"create", "die"}
			if autoRemove {
				want = append(want, "destroy")
			}
			if got := eventActions(t, st); !reflect.DeepEqual(got, want) {
				t.Fatalf("reconciliation: %v, want %v", got, want)
			}
			snapshot, _ := st.ReadEventSnapshot(context.Background())
			if attrs := snapshot.Events[1].Event.Actor.Attributes; attrs["reconciled"] != "true" || attrs["exitCode"] != "137" {
				t.Fatalf("missing reconciliation metadata: %v", attrs)
			}
			if _, _, _, err := st.PruneContainers(true); err != nil {
				t.Fatal(err)
			}
			if got := eventActions(t, st); !reflect.DeepEqual(got, want) {
				t.Fatalf("dry run recorded events: %v", got)
			}
			if _, _, _, err := st.PruneContainers(false); err != nil {
				t.Fatal(err)
			}
			if !autoRemove {
				want = append(want, "destroy")
			}
			if got := eventActions(t, st); !reflect.DeepEqual(got, want) {
				t.Fatalf("prune: %v, want %v", got, want)
			}
		})
	}
}
