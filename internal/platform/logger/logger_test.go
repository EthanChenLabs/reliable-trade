package logger

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"
)

func TestNewJSONWithAttrs(t *testing.T) {
	var buf bytes.Buffer
	l := New(&buf, "debug", "json", "service", "rt")
	l.Debug("hello", "k", 1)

	var m map[string]any
	if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
		t.Fatalf("not json: %v: %s", err, buf.String())
	}
	if m["service"] != "rt" || m["msg"] != "hello" || m["level"] != "DEBUG" {
		t.Fatalf("unexpected record: %v", m)
	}
}

func TestParseLevel(t *testing.T) {
	cases := map[string]slog.Level{"debug": slog.LevelDebug, "WARN": slog.LevelWarn, "error": slog.LevelError, "bogus": slog.LevelInfo, "": slog.LevelInfo}
	for in, want := range cases {
		if got := ParseLevel(in); got != want {
			t.Errorf("ParseLevel(%q)=%v want %v", in, got, want)
		}
	}
}

func TestContextRoundTrip(t *testing.T) {
	l := slog.New(slog.DiscardHandler)
	if FromContext(WithContext(context.Background(), l)) != l {
		t.Fatal("logger not round-tripped")
	}
	if FromContext(context.Background()) != slog.Default() {
		t.Fatal("expected default logger")
	}
}
