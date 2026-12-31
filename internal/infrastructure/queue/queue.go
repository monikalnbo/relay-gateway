package queue

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/monikalnbo/relay-gateway/internal/application/ports"
)

const queueFileName = "pending_settlements.jsonl"

// FileQueue A3 持久化待结算队列：位于 Docker 命名卷内，每次写入执行 file.Sync() + dir.Sync()，
// ReplaceAll 通过临时文件 fsync + rename 原子替换，确保容器强杀/重启不丢账。
type FileQueue struct {
	mu    sync.Mutex
	dir   string
	path  string
	count int
}

func NewFileQueue(dir string) (*FileQueue, error) {
	if err := os.MkdirAll(dir, 0750); err != nil {
		return nil, fmt.Errorf("queue mkdir %q: %w", dir, err)
	}
	q := &FileQueue{
		dir:  dir,
		path: filepath.Join(dir, queueFileName),
	}
	items, err := q.readAllLocked()
	if err != nil {
		return nil, err
	}
	q.count = len(items)
	return q, nil
}

func (q *FileQueue) Enqueue(item ports.PendingSettlement) error {
	line, err := json.Marshal(item)
	if err != nil {
		return err
	}
	line = append(line, '\n')

	q.mu.Lock()
	defer q.mu.Unlock()

	f, err := os.OpenFile(q.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0640)
	if err != nil {
		return err
	}
	if _, err := f.Write(line); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := syncDir(q.dir); err != nil {
		return err
	}
	q.count++
	return nil
}

func (q *FileQueue) Peek() ([]ports.PendingSettlement, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	items, err := q.readAllLocked()
	if err != nil {
		return nil, err
	}
	q.count = len(items)
	return items, nil
}

func (q *FileQueue) ReplaceAll(remaining []ports.PendingSettlement) error {
	q.mu.Lock()
	defer q.mu.Unlock()

	var buf bytes.Buffer
	for _, it := range remaining {
		b, err := json.Marshal(it)
		if err != nil {
			return err
		}
		buf.Write(b)
		buf.WriteByte('\n')
	}

	tmp := q.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0640)
	if err != nil {
		return err
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, q.path); err != nil {
		return err
	}
	if err := syncDir(q.dir); err != nil {
		return err
	}
	q.count = len(remaining)
	return nil
}

func (q *FileQueue) Count() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.count
}

func (q *FileQueue) Close() error { return nil }

func (q *FileQueue) readAllLocked() ([]ports.PendingSettlement, error) {
	f, err := os.Open(q.path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var items []ports.PendingSettlement
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		raw := bytes.TrimSpace(sc.Bytes())
		if len(raw) == 0 {
			continue
		}
		var it ports.PendingSettlement
		if err := json.Unmarshal(raw, &it); err != nil {
			return nil, fmt.Errorf("corrupt pending queue entry: %w", err)
		}
		items = append(items, it)
	}
	return items, sc.Err()
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
