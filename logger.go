package pepeunit

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
	started time.Time
	publish func(context.Context, []LogEntry) error
	mu      sync.Mutex
	sending bool
	entries []LogEntry
	pending []*LogEntry
}

func newLogger(path string, console bool, current func() *Settings) *Logger {
	l := &Logger{path: path, console: console, current: current, started: time.Now()}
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
	l.record(level, "app", message, len(fileOnly) == 0 || !fileOnly[0], true)
}

func (l *Logger) record(level LogLevel, component, message string, publish, flush bool) {
	settings := l.current()
	if logLevels[level] < logLevels[LogLevel(settings.PU_MIN_LOG_LEVEL)] {
		return
	}
	entry := LogEntry{Timestamp: time.Now().UTC().Format(time.RFC3339Nano), Level: string(level), Message: limitLogText(component + ": " + message)}
	if l.console {
		line := strings.NewReplacer("\r", `\r`, "\n", `\n`).Replace(entry.Message)
		_, _ = fmt.Fprintf(os.Stderr, "%d ms %s %s\n", time.Since(l.started).Milliseconds(), strings.ToUpper(entry.Level), line)
	}
	l.mu.Lock()
	l.entries = append(l.entries, entry)
	maximum := l.current().PU_MAX_LOG_LENGTH
	if publish && l.publish != nil && maximum > 0 {
		l.pending = append(l.pending, &entry)
	}
	l.prune(maximum)
	l.persist()
	l.mu.Unlock()
	if publish && flush && l.publish != nil {
		if maximum == 0 {
			_ = l.publish(context.Background(), []LogEntry{entry})
		} else {
			l.flush(context.Background())
		}
	}
}

func (l *Logger) flush(ctx context.Context) {
	l.mu.Lock()
	if l.publish == nil || l.sending {
		l.mu.Unlock()
		return
	}
	l.sending = true
	for {
		count := min(len(l.pending), 32)
		if count == 0 || ctx.Err() != nil {
			l.sending = false
			l.mu.Unlock()
			return
		}
		batch := make([]LogEntry, count)
		for index, entry := range l.pending[:count] {
			batch[index] = *entry
		}
		last := l.pending[count-1]
		l.mu.Unlock()
		err := l.publish(ctx, batch)
		l.mu.Lock()
		if err != nil {
			l.sending = false
			l.mu.Unlock()
			return
		}
		if index := slices.Index(l.pending, last); index >= 0 {
			l.pending = slices.Delete(l.pending, 0, index+1)
		}
	}
}

func (l *Logger) prune(maximum int) {
	if maximum <= 0 {
		l.entries = nil
		l.pending = nil
	} else if cut := len(l.entries) - maximum; cut > 0 {
		l.entries = append([]LogEntry(nil), l.entries[cut:]...)
	}
	if cut := len(l.pending) - maximum; maximum > 0 && cut > 0 {
		l.pending = slices.Delete(l.pending, 0, cut)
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
	l.pending = nil
	l.persist()
}
