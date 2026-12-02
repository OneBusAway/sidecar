package errreport_test

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/OneBusAway/sidecar/internal/errreport"
)

type capture struct {
	msgs  []string
	attrs []map[string]any
}

func (c *capture) Report(_ context.Context, msg string, attrs map[string]any) {
	c.msgs = append(c.msgs, msg)
	c.attrs = append(c.attrs, attrs)
}

func TestHandler_ForwardsErrorsOnly(t *testing.T) {
	var buf bytes.Buffer
	rep := &capture{}
	log := slog.New(errreport.New(slog.NewTextHandler(&buf, nil), rep))

	log.Info("quiet", "k", 1)
	log.Warn("still quiet")
	log.With("region_id", int64(7)).WithGroup("push").Error("send failed", "err", "boom")

	if got := len(rep.msgs); got != 1 {
		t.Fatalf("reported %d records, want 1", got)
	}
	if rep.msgs[0] != "send failed" {
		t.Fatalf("msg %q", rep.msgs[0])
	}
	if rep.attrs[0]["region_id"] != int64(7) || rep.attrs[0]["push.err"] != "boom" {
		t.Fatalf("attrs %v", rep.attrs[0])
	}
	// Everything still reaches the underlying handler.
	for _, want := range []string{"quiet", "still quiet", "send failed", "region_id=7"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("log lacks %q: %q", want, buf.String())
		}
	}
}

func TestHandler_ReportsEvenWhenNextIsQuieter(t *testing.T) {
	var buf bytes.Buffer
	rep := &capture{}
	// A handler that only prints at Error+1 must not stop the reporter.
	next := slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelError + 4})
	log := slog.New(errreport.New(next, rep))
	log.Error("dropped by next")
	if len(rep.msgs) != 1 || buf.Len() != 0 {
		t.Fatalf("reported=%d printed=%q", len(rep.msgs), buf.String())
	}
}

type regionValuer struct {
	id   int64
	name string
}

func (r regionValuer) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Int64("id", r.id),
		slog.String("name", r.name),
		slog.Group("nested", slog.String("tz", "UTC")),
	)
}

func TestHandler_FlattensGroupsAndLogValuers(t *testing.T) {
	var buf bytes.Buffer
	rep := &capture{}
	root := errreport.New(slog.NewTextHandler(&buf, nil), rep)
	log := slog.New(root).
		WithGroup("api").
		With(
			slog.Group("auth", slog.Int64("id", 7)),
			slog.Any("region", regionValuer{id: 1, name: "Puget Sound"}),
			slog.Group("", slog.String("inline_with", "yes")),
		)

	log.Error("request failed",
		slog.Group("req", slog.String("method", "GET"), slog.Group("sub", slog.Int("code", 502))),
		slog.Group("", slog.String("inline_rec", "ok")),
		slog.Any("target", regionValuer{id: 2, name: "Tampa Bay"}),
		"err", "boom",
	)

	if len(rep.attrs) != 1 {
		t.Fatalf("reported %d events, want 1", len(rep.attrs))
	}
	want := map[string]any{
		"api.auth.id":          int64(7),
		"api.region.id":        int64(1),
		"api.region.name":      "Puget Sound",
		"api.region.nested.tz": "UTC",
		"api.inline_with":      "yes",
		"api.req.method":       "GET",
		"api.req.sub.code":     int64(502),
		"api.inline_rec":       "ok",
		"api.target.id":        int64(2),
		"api.target.name":      "Tampa Bay",
		"api.target.nested.tz": "UTC",
		"api.err":              "boom",
	}
	if !reflect.DeepEqual(rep.attrs[0], want) {
		t.Fatalf("attrs mismatch:\ngot:  %#v\nwant: %#v", rep.attrs[0], want)
	}
}

func TestHandler_IgnoresEmptyAttrsGroupsAndWithGroup(t *testing.T) {
	var buf bytes.Buffer
	rep := &capture{}
	base := errreport.New(slog.NewTextHandler(&buf, nil), rep)

	if got := base.WithGroup(""); got != base {
		t.Fatalf("WithGroup(\"\") allocated a new handler instead of returning receiver")
	}
	if got := base.WithAttrs([]slog.Attr{{}}); got != base {
		t.Fatalf("WithAttrs(only zero attr) allocated a new handler instead of returning receiver")
	}

	// Empty WithGroup("") mid-chain must not inject a trailing dot ("push..err").
	log := slog.New(base.WithGroup("push").WithGroup("").WithGroup("nested")).
		With(slog.Attr{}, slog.String("kept", "v"))

	log.Error("failed",
		slog.Attr{},
		slog.Group("empty"),
		slog.Group("only_empty", slog.Attr{}),
		slog.Any("nil_val", nil),
		"err", "timeout",
	)

	if len(rep.attrs) != 1 {
		t.Fatalf("reported %d events, want 1", len(rep.attrs))
	}
	want := map[string]any{
		"push.nested.kept":    "v",
		"push.nested.nil_val": nil,
		"push.nested.err":     "timeout",
	}
	if !reflect.DeepEqual(rep.attrs[0], want) {
		t.Fatalf("attrs mismatch:\ngot:  %#v\nwant: %#v", rep.attrs[0], want)
	}
}
