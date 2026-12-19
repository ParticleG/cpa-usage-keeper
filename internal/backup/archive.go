package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"cpa-usage-keeper/internal/helper"
)

var ErrInsufficientSpace = errors.New("insufficient disk space for database backup")

// 不预支压缩收益；为不可压缩的 DEFLATE 块和文件头额外留出 1% 和一页。
func gzipBudget(size uint64) uint64 { return size + size/100 + 4096 }

func (w *Writer) checkSpace(path string, needed uint64) error {
	available, err := w.available(filepath.Dir(path))
	if err != nil {
		return err
	}
	if available < needed+writeReserve {
		return fmt.Errorf("%w: available=%d required=%d reserve=%d", ErrInsufficientSpace, available, needed+writeReserve, writeReserve)
	}
	return nil
}

func verifySnapshot(ctx context.Context, path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite3", helper.BuildSQLiteFileURI(absolute)+"?mode=ro&immutable=1")
	if err != nil {
		return err
	}
	defer db.Close()
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&result); err != nil {
		return fmt.Errorf("verify SQLite snapshot: %w", err)
	}
	if result != "ok" {
		return fmt.Errorf("verify SQLite snapshot: %s", result)
	}
	return nil
}

// compressAndVerify 在同一文件上回读至 EOF，既验证 gzip 校验和，也与快照逐字节摘要比对。
func (w *Writer) compressAndVerify(ctx context.Context, path string, archive *os.File) (err error) {
	defer func() { err = errors.Join(err, archive.Close()) }()
	snapshot, err := os.Open(path)
	if err != nil {
		return err
	}
	defer snapshot.Close()
	info, err := snapshot.Stat()
	if err != nil {
		return err
	}
	// 快照复制期间业务可能继续写入，压缩前重新核对剩余空间。
	if err := w.checkSpace(path, gzipBudget(uint64(info.Size()))); err != nil {
		return err
	}
	compressed, err := gzip.NewWriterLevel(archive, gzip.BestSpeed)
	if err != nil {
		return err
	}
	original := sha256.New()
	if _, err := io.Copy(io.MultiWriter(compressed, original), contextReader{ctx, snapshot}); err != nil {
		return err
	}
	if err := compressed.Close(); err != nil {
		return err
	}
	if err := archive.Sync(); err != nil {
		return err
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	restored, err := gzip.NewReader(archive)
	if err != nil {
		return err
	}
	defer restored.Close()
	actual := sha256.New()
	size, err := io.Copy(actual, contextReader{ctx, restored})
	if err != nil {
		return err
	}
	if size != info.Size() || !bytes.Equal(actual.Sum(nil), original.Sum(nil)) {
		return errors.New("gzip backup does not match SQLite snapshot")
	}
	return nil
}

type contextReader struct {
	ctx context.Context
	src io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}
