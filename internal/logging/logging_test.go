package logging

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func TestParseLevel(t *testing.T) {
	cases := map[string]slog.Level{
		"debug":   slog.LevelDebug,
		"DEBUG":   slog.LevelDebug,
		"info":    slog.LevelInfo,
		"warn":    slog.LevelWarn,
		"warning": slog.LevelWarn,
		"error":   slog.LevelError,
		"err":     slog.LevelError,
		" WARN ":  slog.LevelWarn,
		"":        slog.LevelInfo,
		"bogus":   slog.LevelInfo,
	}
	for in, want := range cases {
		if got := ParseLevel(in); got != want {
			t.Errorf("ParseLevel(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestSetupJSONHandler(t *testing.T) {
	var buf bytes.Buffer
	log := Setup(Options{Level: "info", Format: "json", Output: &buf})
	log.Info("hello", "k", "v")

	var m map[string]any
	if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
		t.Fatalf("output is not JSON: %v (%q)", err, buf.String())
	}
	if m["level"] != "INFO" || m["msg"] != "hello" || m["k"] != "v" {
		t.Errorf("json record = %v, missing expected fields", m)
	}
}

func TestSetupTextIsDefault(t *testing.T) {
	var buf bytes.Buffer
	log := Setup(Options{Output: &buf}) // no format -> text handler
	log.Warn("careful")
	out := buf.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "msg=careful") {
		t.Errorf("text output = %q, want level=WARN and msg=careful", out)
	}
}

func TestSetupLevelFiltering(t *testing.T) {
	var buf bytes.Buffer
	log := Setup(Options{Level: "warn", Output: &buf})
	log.Info("suppressed")
	log.Warn("emitted")
	out := buf.String()
	if strings.Contains(out, "suppressed") {
		t.Error("an info record must be filtered out at warn level")
	}
	if !strings.Contains(out, "emitted") {
		t.Error("a warn record must be emitted at warn level")
	}
}
