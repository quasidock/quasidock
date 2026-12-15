package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"syscall"
	"time"

	"github.com/quasidock/quasidock/internal/win32"
)

const EventHistoryLimit = 256

// The journal is rewritten only once it holds this many entries. Between
// rewrites an event costs one small in-place write rather than decoding,
// re-encoding and flushing the whole retained history: healthchecks alone can
// record several exec events per second for as long as containers run.
const eventCompactionLimit = 2 * EventHistoryLimit

// Concurrent writers append to or replace the journal while holding its lock.
// Allow for slow disk I/O without letting a stuck writer block lifecycle work
// indefinitely.
const eventWriteLockTimeout = 5 * time.Second

// Journal formats. Version 1 was a single EventSnapshot object republished for
// every event; it is still read, and the next append converts it. Version 2 is
// a header line followed by one EventEntry per line, with contiguous sequences:
//
//	{"version":2}
//	{"sequence":7,"event":{...}}
//	{"sequence":8,"event":{...}}
const (
	legacyEventJournalVersion = 1
	eventJournalVersion       = 2
	eventJournalHeader        = `{"version":2}` + "\n"
)

// Event is the public events JSON/template value. Journal cursors are separate
// so scripts need not depend on the local persistence format.
type Event struct {
	Type     string     `json:"Type"`
	Action   string     `json:"Action"`
	Actor    EventActor `json:"Actor"`
	Scope    string     `json:"scope"`
	Time     int64      `json:"time"`
	TimeNano int64      `json:"timeNano"`
}

type EventActor struct {
	ID         string            `json:"ID"`
	Attributes map[string]string `json:"Attributes"`
}

type EventEntry struct {
	Sequence uint64 `json:"sequence"`
	Event    Event  `json:"event"`
}

type EventSnapshot struct {
	Version      int          `json:"version"`
	LastSequence uint64       `json:"lastSequence"`
	Events       []EventEntry `json:"events"`
}

// eventLock never acquires another store lock. Producers may already own the
// container index or runtime lock; readers must release this before output.
func (s *Store) eventLock(ctx context.Context, exclusive bool) (*Lock, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lock, err := TryLock(s.Path("events.lock"), exclusive)
		if err != nil || lock != nil {
			return lock, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// eventJournal is events.json split into lines. Entries are decoded on demand,
// so an append need not decode the history it leaves untouched.
type eventJournal struct {
	exists bool
	legacy *EventSnapshot // a version 1 journal, decoded whole
	lines  [][]byte       // complete version 2 entries, without newlines
	valid  int64          // bytes up to the end of the last complete line
	size   int64
}

func (s *Store) loadEventJournalNoLock() (*eventJournal, error) {
	data, err := os.ReadFile(s.Path("events.json"))
	if errors.Is(err, os.ErrNotExist) {
		return &eventJournal{}, nil
	}
	if err != nil {
		return nil, err
	}
	return parseEventJournal(data)
}

func parseEventJournal(data []byte) (*eventJournal, error) {
	j := &eventJournal{exists: true, size: int64(len(data))}
	first, rest, terminated := bytes.Cut(data, []byte{'\n'})
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(first, &header); err != nil {
		return nil, fmt.Errorf("reading event journal: %w", err)
	}
	if header.Version == legacyEventJournalVersion {
		snapshot, err := parseLegacyEventJournal(data)
		if err != nil {
			return nil, err
		}
		j.legacy = &snapshot
		return j, nil
	}
	if header.Version != eventJournalVersion || !terminated {
		return nil, errors.New("invalid or unsupported event journal")
	}
	j.valid = int64(len(first) + 1)
	for len(rest) > 0 {
		line, next, terminated := bytes.Cut(rest, []byte{'\n'})
		if !terminated {
			// An append cut short by a crash leaves an unterminated tail.
			// Readers ignore it and the next append truncates it.
			break
		}
		if len(line) == 0 {
			return nil, errors.New("invalid event journal entry")
		}
		j.lines = append(j.lines, line)
		j.valid += int64(len(line) + 1)
		rest = next
	}
	return j, nil
}

func parseLegacyEventJournal(data []byte) (EventSnapshot, error) {
	var snapshot EventSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return EventSnapshot{}, fmt.Errorf("reading event journal: %w", err)
	}
	if snapshot.Version != legacyEventJournalVersion || len(snapshot.Events) > EventHistoryLimit ||
		uint64(len(snapshot.Events)) != min(snapshot.LastSequence, uint64(EventHistoryLimit)) {
		return EventSnapshot{}, errors.New("invalid or unsupported event journal")
	}
	for i, entry := range snapshot.Events {
		if entry.Sequence != snapshot.LastSequence-uint64(len(snapshot.Events)-1-i) {
			return EventSnapshot{}, errors.New("invalid event journal sequence")
		}
	}
	return snapshot, nil
}

func eventLineSequence(line []byte) (uint64, error) {
	// Decoding only the sequence still rejects a syntactically broken line.
	var entry struct {
		Sequence uint64 `json:"sequence"`
	}
	if err := json.Unmarshal(line, &entry); err != nil {
		return 0, fmt.Errorf("reading event journal: %w", err)
	}
	if entry.Sequence == 0 {
		return 0, errors.New("invalid event journal sequence")
	}
	return entry.Sequence, nil
}

func decodeEventLines(lines [][]byte) ([]EventEntry, error) {
	entries := make([]EventEntry, len(lines))
	for i, line := range lines {
		if err := json.Unmarshal(line, &entries[i]); err != nil {
			return nil, fmt.Errorf("reading event journal: %w", err)
		}
		if entries[i].Sequence == 0 || i > 0 && entries[i].Sequence != entries[i-1].Sequence+1 {
			return nil, errors.New("invalid event journal sequence")
		}
	}
	return entries, nil
}

// lastSequence checks the journal's extent from its first and last entries
// without decoding the events between them. Full validation happens whenever
// the retained window is read and before compaction discards anything.
func (j *eventJournal) lastSequence() (uint64, error) {
	if j.legacy != nil {
		return j.legacy.LastSequence, nil
	}
	if len(j.lines) == 0 {
		return 0, nil
	}
	first, err := eventLineSequence(j.lines[0])
	if err != nil {
		return 0, err
	}
	last, err := eventLineSequence(j.lines[len(j.lines)-1])
	if err != nil {
		return 0, err
	}
	// Compaction always keeps a full window, so a shorter journal starts at 1.
	if last < first || last-first != uint64(len(j.lines)-1) || first != 1 && len(j.lines) < EventHistoryLimit {
		return 0, errors.New("invalid event journal sequence")
	}
	return last, nil
}

func (j *eventJournal) snapshot() (EventSnapshot, error) {
	if j.legacy != nil {
		return *j.legacy, nil
	}
	if _, err := j.lastSequence(); err != nil {
		return EventSnapshot{}, err
	}
	entries, err := decodeEventLines(j.lines[max(0, len(j.lines)-EventHistoryLimit):])
	if err != nil {
		return EventSnapshot{}, err
	}
	snapshot := EventSnapshot{Version: legacyEventJournalVersion, Events: entries}
	if len(entries) != 0 {
		snapshot.LastSequence = entries[len(entries)-1].Sequence
	}
	return snapshot, nil
}

func (s *Store) readEventsNoLock() (EventSnapshot, error) {
	j, err := s.loadEventJournalNoLock()
	if err != nil {
		return EventSnapshot{}, err
	}
	return j.snapshot()
}

// ReadEventSnapshot copies the retained history under a shared, cancellable
// lock. A missing journal is empty; malformed journals are never reset silently.
func (s *Store) ReadEventSnapshot(ctx context.Context) (EventSnapshot, error) {
	lock, err := s.eventLock(ctx, false)
	if err != nil {
		return EventSnapshot{}, err
	}
	defer lock.Release()
	return s.readEventsNoLock()
}

// AppendEvent serializes writers across processes. Readers hold the same lock,
// so they never observe a partial append. State changes and this journal are
// deliberately not a single transaction. Call RecordContainerEvent for
// warning-only lifecycle recording.
func (s *Store) AppendEvent(event Event) error {
	ctx, cancel := context.WithTimeout(context.Background(), eventWriteLockTimeout)
	defer cancel()
	lock, err := s.eventLock(ctx, true)
	if err != nil {
		return err
	}
	defer lock.Release()
	j, err := s.loadEventJournalNoLock()
	if err != nil {
		return err
	}
	last, err := j.lastSequence()
	if err != nil {
		return err
	}
	if last == math.MaxUint64 {
		return errors.New("event journal sequence exhausted")
	}
	now := time.Now().UTC()
	event.Time, event.TimeNano = now.Unix(), now.UnixNano()
	line, err := json.Marshal(EventEntry{Sequence: last + 1, Event: event})
	if err != nil {
		return err
	}
	line = append(line, '\n')
	if j.exists && j.legacy == nil && len(j.lines) < eventCompactionLimit {
		return s.appendEventLine(j, line)
	}
	return s.rewriteEventJournal(j, line)
}

// appendEventLine adds one entry in place without flushing it: events are
// advisory, and a flush per event dominated the cost of busy healthchecks. A
// crash can lose the newest entries or leave an unterminated tail, which
// readers ignore and this truncates before writing.
func (s *Store) appendEventLine(j *eventJournal, line []byte) error {
	f, err := openEventJournalForWrite(s.Path("events.json"))
	if err != nil {
		return err
	}
	if j.valid < j.size {
		if err := f.Truncate(j.valid); err != nil {
			return errors.Join(err, f.Close())
		}
	}
	_, err = f.WriteAt(line, j.valid)
	return errors.Join(err, f.Close())
}

func openEventJournalForWrite(path string) (*os.File, error) {
	for attempt := 0; ; attempt++ {
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err == nil || attempt == 10 || !errors.Is(err, syscall.Errno(win32.ERROR_SHARING_VIOLATION)) {
			return f, err
		}
		// Scanners and indexers can briefly open the journal without write
		// sharing. Wait as long as a replacing rename would.
		time.Sleep(100 * time.Millisecond)
	}
}

// rewriteEventJournal atomically publishes the retained window plus line. It
// runs for the first event, to convert a version 1 journal, and once the
// journal reaches eventCompactionLimit entries. It is the only writer that
// discards entries, so it validates all of them first: a malformed journal is
// never reset silently.
func (s *Store) rewriteEventJournal(j *eventJournal, line []byte) error {
	var retained [][]byte
	if j.legacy != nil {
		for _, entry := range j.legacy.Events {
			data, err := json.Marshal(entry)
			if err != nil {
				return err
			}
			retained = append(retained, data)
		}
	} else {
		if _, err := decodeEventLines(j.lines); err != nil {
			return err
		}
		retained = j.lines
	}
	retained = retained[max(0, len(retained)-(EventHistoryLimit-1)):]
	var data bytes.Buffer
	data.WriteString(eventJournalHeader)
	for _, entry := range retained {
		data.Write(entry)
		data.WriteByte('\n')
	}
	data.Write(line)
	// A sibling temporary file stays on the same volume and outside prune's tmp
	// directory. Readers open and close the journal while holding events.lock.
	f, err := os.CreateTemp(s.Root, ".events-*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, writeErr := f.Write(data.Bytes())
	if writeErr == nil {
		writeErr = f.Sync()
	}
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return RenameRetrying(f.Name(), s.Path("events.json"), 1000)
}

// RecordContainerEvent captures metadata before records can be removed and
// never changes the outcome of the operation being observed.
func (s *Store) RecordContainerEvent(rec *ContainerRecord, action string, attributes map[string]string) {
	attrs := make(map[string]string, len(rec.Config.Labels)+len(attributes)+4)
	for key, value := range rec.Config.Labels {
		attrs[key] = value
	}
	attrs["name"] = rec.BareName()
	attrs["image"] = rec.ImageRef
	attrs["imageID"] = rec.Image
	if rec.State.RunID != "" {
		attrs["runID"] = rec.State.RunID
	}
	for key, value := range attributes {
		attrs[key] = value
	}
	err := s.AppendEvent(Event{Type: "container", Action: action, Scope: "local",
		Actor: EventActor{ID: rec.ID, Attributes: attrs}})
	if err != nil {
		out := s.EventWarnings
		if out == nil {
			out = os.Stderr
		}
		_, _ = fmt.Fprintf(out, "warning: recording container %s event for %s: %v\n", action, rec.ShortID(), err)
	}
}

// RecordLiveContainerEvent refreshes names held in long-lived supervisors.
// Unlike RecordContainerEvent, it must be called outside the container index lock.
func (s *Store) RecordLiveContainerEvent(rec *ContainerRecord, action string, attributes map[string]string) {
	copy := *rec
	// Keep name lookup and append ordered with rename's index-locked event.
	if lk, err := s.containersLock(false); err == nil {
		defer lk.Release()
		if current, err := s.readRawContainer(rec.ID); err == nil {
			copy.Name = current.Name
		}
	}
	s.RecordContainerEvent(&copy, action, attributes)
}

func (s *Store) recordContainerTransition(before ContainerState, rec *ContainerRecord, reconciled bool) {
	if before.RunID != rec.State.RunID {
		// A new run first saves its created state; only its later launch counts.
		return
	}
	if !before.Running && rec.State.Running && rec.State.Launched {
		s.RecordContainerEvent(rec, "start", nil)
	}
	if before.Running && rec.State.Running && before.Paused != rec.State.Paused {
		action := "unpause"
		if rec.State.Paused {
			action = "pause"
		}
		s.RecordContainerEvent(rec, action, nil)
	}
	if (before.Running || before.Launched && before.Status != "exited" && !before.Restarting) && rec.State.Status == "exited" && !rec.State.Running {
		attrs := map[string]string{"exitCode": strconv.Itoa(rec.State.ExitCode)}
		if reconciled {
			attrs["reconciled"] = "true"
		}
		s.RecordContainerEvent(rec, "die", attrs)
	}
}
