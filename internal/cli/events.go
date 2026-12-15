package cli

import (
	"bytes"
	stdcontext "context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/store"
)

const eventsUsage = "usage: quasidock events [--since TIME] [--until TIME] [-f|--filter KEY=VALUE] [--format json|TEMPLATE]"

type eventOptions struct {
	since, until *time.Time
	format       string
	filters      map[string][]string
}

func parseEventTime(raw string, now time.Time) (time.Time, error) {
	return parseCommandTime(raw, now)
}

// parseCommandTime shares local timestamp and relative-duration syntax across commands.
func parseCommandTime(raw string, now time.Time) (time.Time, error) {
	parts := strings.Split(raw, ".")
	if len(parts) <= 2 {
		seconds, err := strconv.ParseInt(parts[0], 10, 64)
		if err == nil {
			var nanos int64
			valid := true
			if len(parts) == 2 {
				fraction := parts[1]
				valid = len(fraction) > 0 && len(fraction) <= 9
				for _, ch := range fraction {
					valid = valid && ch >= '0' && ch <= '9'
				}
				if valid {
					nanos, _ = strconv.ParseInt(fraction+strings.Repeat("0", 9-len(fraction)), 10, 64)
					if strings.HasPrefix(raw, "-") {
						nanos = -nanos
					}
				}
			}
			if valid {
				return time.Unix(seconds, nanos), nil
			}
		}
	}
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return ts, nil
	}
	for _, layout := range []string{"2006-01-02T15:04:05.999999999", "2006-01-02T15:04", "2006-01-02"} {
		if ts, err := time.ParseInLocation(layout, raw, now.Location()); err == nil {
			return ts, nil
		}
	}
	if duration, err := time.ParseDuration(raw); err == nil {
		// Avoid negating the minimum representable duration.
		if duration == time.Duration(-1<<63) {
			return now.Add(time.Duration(1<<63 - 1)).Add(time.Nanosecond), nil
		}
		return now.Add(-duration), nil
	}
	return time.Time{}, fmt.Errorf("invalid time %q: use a Unix timestamp, RFC3339/local date-time, or Go duration", raw)
}

func bindEventFlags(fs *pflag.FlagSet, opts *eventOptions, now func() time.Time) {
	opts.filters = make(map[string][]string)
	fs.Var(newFuncValue("TIME", func(raw string) error {
		ts, err := parseEventTime(raw, now())
		if err != nil {
			return err
		}
		opts.since = &ts
		return nil
	}), "since", "Show all events created since timestamp")
	fs.Var(newFuncValue("TIME", func(raw string) error {
		ts, err := parseEventTime(raw, now())
		if err != nil {
			return err
		}
		opts.until = &ts
		return nil
	}), "until", "Stream events until this timestamp")
	fs.StringVar(&opts.format, "format", "", "Format the output using json or a Go template")
	fs.VarP(newFuncValue("KEY=VALUE", func(value string) error {
		key, val, ok := strings.Cut(value, "=")
		if !ok || val == "" {
			return fmt.Errorf("invalid events filter %q: expected KEY=VALUE with a nonempty value", value)
		}
		switch key {
		case "event", "container", "image":
		case "type":
			if val != "container" {
				return errors.New("events supports only type=container")
			}
		default:
			return fmt.Errorf("unsupported events filter %q: use event, container, image, or type", key)
		}
		opts.filters[key] = append(opts.filters[key], val)
		return nil
	}), "filter", "f", "Filter output based on conditions provided")
}

func finalizeEventOptions(fs *pflag.FlagSet, opts eventOptions, posArgs []string) (eventOptions, error) {
	if len(posArgs) != 0 {
		return opts, fmt.Errorf("unexpected events argument %q; %s", posArgs[0], eventsUsage)
	}
	if fs.Changed("format") && opts.format == "" {
		return opts, errors.New("events --format needs a nonempty value")
	}
	if opts.since != nil && opts.until != nil && opts.since.After(*opts.until) {
		return opts, errors.New("events --since must not be later than --until")
	}
	return opts, nil
}

func parseEventOptions(args []string, now time.Time) (eventOptions, error) {
	var opts eventOptions
	fs := newFlagSet("events", true)
	bindEventFlags(fs, &opts, func() time.Time { return now })
	if err := parseFlagSet(fs, true, args); err != nil {
		return opts, err
	}
	return finalizeEventOptions(fs, opts, fs.Args())
}

func (opts eventOptions) matches(event store.Event) bool {
	ts := time.Unix(0, event.TimeNano)
	if opts.since != nil && ts.Before(*opts.since) || opts.until != nil && !ts.Before(*opts.until) {
		return false
	}
	for key, values := range opts.filters {
		matched := false
		for _, value := range values {
			switch key {
			case "event":
				matched = matched || value == event.Action || (value == "health_status" && strings.HasPrefix(event.Action, "health_status:"))
			case "type":
				matched = matched || value == event.Type
			case "image":
				matched = matched || value == event.Actor.Attributes["image"] || value == event.Actor.Attributes["imageID"]
			case "container":
				lower := strings.ToLower(value)
				hex := len(lower) >= 2 && len(lower) <= 64
				for _, ch := range lower {
					hex = hex && (ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f')
				}
				matched = matched || strings.EqualFold(strings.TrimPrefix(value, "/"), event.Actor.Attributes["name"]) ||
					hex && strings.HasPrefix(strings.ToLower(event.Actor.ID), lower)
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

func eventRenderer(out io.Writer, format string) (func(store.Event) error, error) {
	if format == "json" {
		encoder := json.NewEncoder(out)
		return func(event store.Event) error { return encoder.Encode(event) }, nil
	}
	var tmpl *template.Template
	if format != "" {
		var err error
		tmpl, err = template.New("events").Funcs(template.FuncMap{
			"json": func(value any) (string, error) {
				data, err := json.Marshal(value)
				return string(data), err
			},
		}).Parse(format)
		if err != nil {
			return nil, err
		}
	}
	return func(event store.Event) error {
		var buf bytes.Buffer
		if tmpl != nil {
			if err := tmpl.Execute(&buf, event); err != nil {
				return err
			}
		} else {
			fmt.Fprintf(&buf, "%s %s %s %s", time.Unix(0, event.TimeNano).UTC().Format(time.RFC3339Nano), event.Type, event.Action, event.Actor.ID)
			keys := make([]string, 0, len(event.Actor.Attributes))
			for key := range event.Actor.Attributes {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			if len(keys) > 0 {
				buf.WriteString(" (")
				for i, key := range keys {
					if i > 0 {
						buf.WriteString(", ")
					}
					fmt.Fprintf(&buf, "%s=%s", key, event.Actor.Attributes[key])
				}
				buf.WriteByte(')')
			}
		}
		buf.WriteByte('\n')
		_, err := out.Write(buf.Bytes())
		return err
	}, nil
}

func streamEvents(ctx stdcontext.Context, st *store.Store, opts eventOptions, out, warnings io.Writer, interval time.Duration) error {
	render, err := eventRenderer(out, opts.format)
	if err != nil {
		return err
	}
	var notifyCh <-chan struct{}
	if watcher, err := st.StartEventWatcher(); err == nil {
		defer watcher.Close()
		ch, unsub := watcher.Subscribe()
		defer unsub()
		notifyCh = ch
	}
	snapshot, err := st.ReadEventSnapshot(ctx)
	if err != nil {
		return err
	}
	var cursor uint64
	if opts.since == nil {
		cursor = snapshot.LastSequence
	}
	consume := func(snapshot store.EventSnapshot, initial bool) error {
		if snapshot.LastSequence < cursor {
			return errors.New("event journal was reset while following")
		}
		if !initial && len(snapshot.Events) > 0 && snapshot.Events[0].Sequence-1 > cursor {
			_, _ = fmt.Fprintln(warnings, "warning: events follower fell behind retained history; continuing with the oldest available event")
		}
		for _, entry := range snapshot.Events {
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.Sequence > cursor && opts.matches(entry.Event) {
				if err := render(entry.Event); err != nil {
					return err
				}
			}
		}
		cursor = snapshot.LastSequence
		return nil
	}
	if err := consume(snapshot, true); err != nil {
		return err
	}
	if opts.until != nil && !time.Now().Before(*opts.until) {
		// Output may have blocked while more in-range events were published.
		// Take a final snapshot even when the initial replay passed the deadline.
		snapshot, err := st.ReadEventSnapshot(ctx)
		if err != nil {
			return err
		}
		return consume(snapshot, false)
	}
	pollInterval := interval
	if notifyCh != nil {
		pollInterval = max(5*time.Second, interval)
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var until <-chan time.Time
	if opts.until != nil {
		timer := time.NewTimer(time.Until(*opts.until))
		defer timer.Stop()
		until = timer.C
	}
	for {
		finished := false
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-notifyCh:
		case <-ticker.C:
		case <-until:
			finished = true
		}
		snapshot, err := st.ReadEventSnapshot(ctx)
		if err != nil {
			return err
		}
		if err := consume(snapshot, false); err != nil {
			return err
		}
		if finished {
			return nil
		}
	}
}

func eventsCommand(ctx *context.Context, args []string) (uint32, error) {
	opts, err := parseEventOptions(args, time.Now())
	if err != nil {
		return 1, err
	}
	return runEvents(ctx, opts, false)
}

func runEvents(ctx *context.Context, opts eventOptions, openStore bool) (uint32, error) {
	if _, err := eventRenderer(ctx.Stdout, opts.format); err != nil {
		return 1, err
	}
	if openStore {
		if err := openCommandStore(ctx); err != nil {
			return 1, err
		}
	}
	cancel, stop := signal.NotifyContext(stdcontext.Background(), os.Interrupt)
	defer stop()
	if err := streamEvents(cancel, ctx.Store, opts, ctx.Stdout, ctx.Stderr, 100*time.Millisecond); err != nil {
		if cancel.Err() != nil {
			return 130, nil
		}
		return 1, err
	}
	return 0, nil
}

func newEventsCmd(ctx *context.Context) *cobra.Command {
	var opts eventOptions
	cmd := &cobra.Command{
		Use:   "events [OPTIONS]",
		Short: "Get real time events from the store",
		Long:  eventsUsage + "\nFilters: event, container, image, type=container. Retains the latest 256 events.\nWithout --since, follows new events. Positive durations refer to the past.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			finalized, err := finalizeEventOptions(cmd.Flags(), opts, args)
			if err != nil {
				return err
			}
			code, err := runEvents(ctx, finalized, true)
			return withCode(code, err)
		},
	}
	bindEventFlags(cmd.Flags(), &opts, ctx.Now)
	return cmd
}
