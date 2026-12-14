package pepeunit

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

type LogEntry struct {
	Timestamp string `json:"create_datetime,omitempty"`
	Level     string `json:"level"`
	Message   string `json:"text"`
}

type Logger struct {
	path    string
	console bool
	current func() *Settings
	publish func(LogEntry)
	mu      sync.Mutex
	entries []LogEntry
}

func newLogger(path string, console bool, current func() *Settings) *Logger {
	l := &Logger{path: path, console: console, current: current}
	file, err := os.Open(path)
	if err != nil {
		return l
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	settings := current()
	for scanner.Scan() {
		var entry LogEntry
		if json.Unmarshal(scanner.Bytes(), &entry) != nil {
			continue
		}
		if _, valid := logLevels[LogLevel(entry.Level)]; valid {
			entry.Message = limitLogText(entry.Message)
			l.entries = append(l.entries, entry)
			l.prune(settings.PU_MAX_LOG_LENGTH)
		}
	}
	return l
}

func limitLogText(text string) string {
	text = strings.ToValidUTF8(text, "\uFFFD")
	if len(text) <= 4096 {
		return text
	}
	end := 4096
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}

func (l *Logger) log(level LogLevel, message string, fileOnly []bool) {
	settings := l.current()
	if logLevels[level] < logLevels[LogLevel(settings.PU_MIN_LOG_LEVEL)] {
		return
	}
	entry := LogEntry{Timestamp: time.Now().UTC().Format(time.RFC3339), Level: string(level), Message: limitLogText(message)}
	if l.console {
		_, _ = fmt.Fprintf(os.Stderr, "%s %s %s\n", entry.Timestamp, entry.Level, entry.Message)
	}
	l.mu.Lock()
	l.entries = append(l.entries, entry)
	l.prune(l.current().PU_MAX_LOG_LENGTH)
	l.persist()
	l.mu.Unlock()
	if l.publish != nil && (len(fileOnly) == 0 || !fileOnly[0]) {
		l.publish(entry)
	}
}

func (l *Logger) prune(maximum int) {
	if maximum <= 0 {
		l.entries = nil
	} else if cut := len(l.entries) - maximum; cut > 0 {
		l.entries = append([]LogEntry(nil), l.entries[cut:]...)
	}
}

// Existing records are rewritten atomically so log files never retain the discarded prefix.
func (l *Logger) persist() {
	if l.path == "" {
		return
	}
	var data bytes.Buffer
	encoder := json.NewEncoder(&data)
	for _, entry := range l.entries {
		if err := encoder.Encode(entry); err != nil {
			return
		}
	}
	if err := os.MkdirAll(filepath.Dir(l.path), 0755); err == nil {
		_ = writeFileAtomic(l.path, data.Bytes(), 0600)
	}
}

func (l *Logger) refreshLimit() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prune(l.current().PU_MAX_LOG_LENGTH)
	l.persist()
}

func (l *Logger) entriesSnapshot() []LogEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]LogEntry(nil), l.entries...)
}

func (l *Logger) Debug(message string, fileOnly ...bool) {
	l.log(LogLevelDebug, message, fileOnly)
}

func (l *Logger) Info(message string, fileOnly ...bool) {
	l.log(LogLevelInfo, message, fileOnly)
}

func (l *Logger) Warning(message string, fileOnly ...bool) {
	l.log(LogLevelWarning, message, fileOnly)
}

func (l *Logger) Error(message string, fileOnly ...bool) {
	l.log(LogLevelError, message, fileOnly)
}

func (l *Logger) Critical(message string, fileOnly ...bool) {
	l.log(LogLevelCritical, message, fileOnly)
}

func (l *Logger) GetFullLog() []map[string]any {
	entries := l.entriesSnapshot()
	result := make([]map[string]any, 0, len(entries))
	for _, entry := range entries {
		result = append(result, map[string]any{"create_datetime": entry.Timestamp, "level": entry.Level, "text": entry.Message})
	}
	return result
}

func (l *Logger) ResetLog() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = nil
	l.persist()
}
