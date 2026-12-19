package backup

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBackupSpacePreservesWriteReserveAndPreviousBackup(t *testing.T) {
	db, err := sql.Open("sqlite3", filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	// WAL 中还有未 checkpoint 的表页；仅按主文件大小估算会放行空间不足的快照。
	if _, err := db.Exec(`PRAGMA page_size=4096; PRAGMA journal_mode=WAL; CREATE TABLE records(v TEXT); INSERT INTO records VALUES ('saved')`); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	writer := NewWriter(root)
	now := time.Date(2026, 4, 16, 12, 0, 0, 0, time.Local)
	previous, err := writer.WriteDatabase(t.Context(), db, now)
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(previous)
	if err != nil {
		t.Fatal(err)
	}
	// 两个 4 KiB 页面，另计压缩最坏开销 1% + 4096 字节和业务预留 1 GiB。
	const required = (1 << 30) + 2*8192 + 81 + 4096
	for _, tc := range []struct {
		name          string
		before, after uint64
		wantErr       error
	}{
		{"one byte short", required - 1, required, ErrInsufficientSpace},
		{"space consumed during copy", required, required - 8192 - 1, ErrInsufficientSpace},
		{"exact boundary", required, required - 8192, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			available := tc.before
			writer.available = func(dir string) (uint64, error) {
				if dir != filepath.Dir(previous) {
					t.Fatalf("measured space on %s instead of backup filesystem", dir)
				}
				value := available
				available = tc.after
				return value, nil
			}
			path, err := writer.WriteDatabase(t.Context(), db, now.Add(time.Hour))
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("backup error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil {
				if _, err := os.Stat(path); err != nil {
					t.Fatalf("no backup at exact boundary: %v", err)
				}
				return
			}
			entries, err := os.ReadDir(filepath.Dir(previous))
			if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(previous) {
				t.Fatalf("expected only previous backup after skip, got %v, %v", entries, err)
			}
			if got, err := os.ReadFile(previous); err != nil || !bytes.Equal(got, original) {
				t.Fatalf("previous backup changed: %v", err)
			}
		})
	}
}
