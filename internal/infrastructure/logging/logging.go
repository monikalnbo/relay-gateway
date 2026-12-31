package logging

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Logger 统一 JSON 日志流，按大小轮转；永不记录提示词/回复原文与密钥。
type Logger struct {
	mu      sync.Mutex
	out     io.Writer
	file    *os.File
	path    string
	maxSize int64
	written int64
}

func NewStdout() *Logger {
	return &Logger{out: os.Stdout}
}

func NewFile(path string, maxMB int) (*Logger, error) {
	if path == "" {
		return NewStdout(), nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0640)
	if err != nil {
		return nil, err
	}
	info, _ := f.Stat()
	var sz int64
	if info != nil {
		sz = info.Size()
	}
	if maxMB <= 0 {
		maxMB = 100
	}
	return &Logger{
		out:     io.MultiWriter(os.Stdout, f),
		file:    f,
		path:    path,
		maxSize: int64(maxMB) * 1024 * 1024,
		written: sz,
	}, nil
}

func (l *Logger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		return l.file.Close()
	}
	return nil
}

func (l *Logger) Info(module, reqID, msg string, fields map[string]any) {
	l.log("info", module, reqID, msg, fields)
}

func (l *Logger) Warn(module, reqID, msg string, fields map[string]any) {
	l.log("warn", module, reqID, msg, fields)
}

func (l *Logger) Error(module, reqID, msg string, fields map[string]any) {
	l.log("error", module, reqID, msg, fields)
}

func (l *Logger) log(level, module, reqID, msg string, fields map[string]any) {
	rec := map[string]any{
		"time":   time.Now().UTC().Format(time.RFC3339Nano),
		"level":  level,
		"module": module,
		"msg":    msg,
	}
	if reqID != "" {
		rec["request_id"] = reqID
	}
	for k, v := range fields {
		// 防御性脱敏：拦截常见密钥字段名
		if k == "api_key" || k == "password" || k == "secret" || k == "master_key" || k == "authorization" {
			rec[k] = "[REDACTED]"
			continue
		}
		rec[k] = v
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	line = append(line, '\n')

	l.mu.Lock()
	defer l.mu.Unlock()
	l.maybeRotateLocked(int64(len(line)))
	n, _ := l.out.Write(line)
	l.written += int64(n)
}

func (l *Logger) maybeRotateLocked(incoming int64) {
	if l.file == nil || l.maxSize <= 0 || l.written+incoming <= l.maxSize {
		return
	}
	_ = l.file.Close()
	rotated := l.path + "." + time.Now().UTC().Format("20060102-150405")
	_ = os.Rename(l.path, rotated)
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0640)
	if err != nil {
		l.file = nil
		l.out = os.Stdout
		return
	}
	l.file = f
	l.out = io.MultiWriter(os.Stdout, f)
	l.written = 0
}
