package pepeunit

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
)

func TestLoggerBuffersOnlyUnsentRecordsWithinLimit(t *testing.T) {
	settings := defaultSettings("")
	settings.PU_MAX_LOG_LENGTH = 2
	logger := newLogger(filepath.Join(t.TempDir(), "log.ndjson"), false, func() *Settings { return settings })
	var received []LogEntry
	connected := false
	logger.publish = func(_ context.Context, entries []LogEntry) error {
		if !connected {
			return errors.New("offline")
		}
		received = append(received, entries...)
		return nil
	}
	logger.Debug("filtered")
	logger.Info("first")
	logger.Info("second")
	logger.record(LogLevelError, "mqtt", "connection lost; retrying", true, false)
	connected = true
	logger.flush(context.Background())
	logger.flush(context.Background())
	if len(received) != 2 || received[0].Level != "Info" || received[0].Message != "app: second" ||
		received[1].Level != "Error" || received[1].Message != "mqtt: connection lost; retrying" {
		t.Fatalf("unexpected replay: %+v", received)
	}
	if !reflect.DeepEqual(received, logger.entriesSnapshot()) {
		t.Fatal("replay changed the local log history")
	}
}
