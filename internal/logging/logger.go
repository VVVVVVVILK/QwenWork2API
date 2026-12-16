package logging

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"
)

// Level 表示日志级别。
type Level int

const (
	LevelDebug Level = iota
	LevelInfo
	LevelWarn
	LevelError
)

// ParseLevel 将字符串解析为日志级别，未知值回落为 LevelInfo。
func ParseLevel(s string) Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return LevelDebug
	case "warn", "warning":
		return LevelWarn
	case "error":
		return LevelError
	default:
		return LevelInfo
	}
}

func (l Level) String() string {
	switch l {
	case LevelDebug:
		return "DEBUG"
	case LevelInfo:
		return "INFO"
	case LevelWarn:
		return "WARN"
	case LevelError:
		return "ERROR"
	default:
		return "INFO"
	}
}

// Entry 表示单条结构化日志，供 Web 控制台实时查看。
type Entry struct {
	Seq     int64  `json:"seq"`
	Time    string `json:"time"`
	Level   string `json:"level"`
	Module  string `json:"module"`
	Message string `json:"message"`
}

// Logger 提供线程安全的控制台输出与内存环形缓冲区。
type Logger struct {
	mu      sync.RWMutex
	level   Level
	out     io.Writer
	ring    []Entry
	cap     int
	next    int
	count   int
	seq     int64
}

// New 创建一个带内存环形缓冲区的 Logger。
func New(level string, capacity int) *Logger {
	if capacity <= 0 {
		capacity = 500
	}
	return &Logger{
		level: ParseLevel(level),
		out:   os.Stdout,
		ring:  make([]Entry, capacity),
		cap:   capacity,
	}
}

// SetOutput 允许替换底层输出流（主要用于测试）。
func (l *Logger) SetOutput(w io.Writer) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w != nil {
		l.out = w
	}
}

// SetLevel 动态更新日志过滤级别。
func (l *Logger) SetLevel(level string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.level = ParseLevel(level)
}

// GetLevel 返回当前日志级别字符串。
func (l *Logger) GetLevel() string {
	l.mu.RLock()
	defer l.mu.RUnlock()
	return strings.ToLower(l.level.String())
}

func (l *Logger) logf(lvl Level, module, format string, args ...any) {
	l.mu.Lock()
	if lvl < l.level {
		l.mu.Unlock()
		return
	}
	msg := format
	if len(args) > 0 {
		msg = fmt.Sprintf(format, args...)
	}
	now := time.Now().Format("2006-01-02 15:04:05")
	l.seq++
	entry := Entry{
		Seq:     l.seq,
		Time:    now,
		Level:   lvl.String(),
		Module:  module,
		Message: msg,
	}
	l.ring[l.next] = entry
	l.next = (l.next + 1) % l.cap
	if l.count < l.cap {
		l.count++
	}
	out := l.out
	l.mu.Unlock()

	if out != nil {
		_, _ = fmt.Fprintf(out, "%s [%s] [%s] %s\n", entry.Time, entry.Level, entry.Module, entry.Message)
	}
}

func (l *Logger) Debug(module, format string, args ...any) { l.logf(LevelDebug, module, format, args...) }
func (l *Logger) Info(module, format string, args ...any)  { l.logf(LevelInfo, module, format, args...) }
func (l *Logger) Warn(module, format string, args ...any)  { l.logf(LevelWarn, module, format, args...) }
func (l *Logger) Error(module, format string, args ...any) { l.logf(LevelError, module, format, args...) }

// Recent 返回最近 limit 条日志（按时间升序），可选按级别与模块过滤。
func (l *Logger) Recent(limit int, minLevel, module string) []Entry {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.count == 0 {
		return []Entry{}
	}
	if limit <= 0 || limit > l.count {
		limit = l.count
	}
	filterLvl := LevelDebug
	hasLvl := strings.TrimSpace(minLevel) != ""
	if hasLvl {
		filterLvl = ParseLevel(minLevel)
	}
	modFilter := strings.ToLower(strings.TrimSpace(module))

	start := (l.next - l.count + l.cap) % l.cap
	all := make([]Entry, 0, l.count)
	for i := 0; i < l.count; i++ {
		e := l.ring[(start+i)%l.cap]
		if hasLvl && ParseLevel(e.Level) < filterLvl {
			continue
		}
		if modFilter != "" && strings.ToLower(e.Module) != modFilter {
			continue
		}
		all = append(all, e)
	}
	if len(all) > limit {
		all = all[len(all)-limit:]
	}
	return all
}

// Clear 清空内存日志缓冲。
func (l *Logger) Clear() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.next = 0
	l.count = 0
}
