package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"

	"cpa-usage-keeper/internal/helper"

	"github.com/mattn/go-sqlite3"
)

const (
	backupTimeLayout = "20060102T150405.000000000"
	writeReserve     = 1 << 30
)

type Writer struct {
	dir       string
	available func(string) (uint64, error)
}

func NewWriter(dir string) *Writer {
	return &Writer{dir: strings.TrimSpace(dir), available: helper.AvailableDiskBytes}
}

func (w *Writer) WriteDatabase(ctx context.Context, db *sql.DB, backupAt time.Time) (string, error) {
	return w.writeDatabase(ctx, db, backupAt, true)
}

// WriteMigrationDatabase 的结果供迁移直接用 SQLite 打开并绑定指纹，不参与定时轮换。
func (w *Writer) WriteMigrationDatabase(ctx context.Context, db *sql.DB, backupAt time.Time) (string, error) {
	return w.writeDatabase(ctx, db, backupAt, false)
}

func (w *Writer) writeDatabase(ctx context.Context, db *sql.DB, backupAt time.Time, compress bool) (path string, err error) {
	if w == nil {
		return "", fmt.Errorf("backup writer is nil")
	}
	if w.dir == "" {
		return "", fmt.Errorf("backup directory is required")
	}
	if db == nil {
		return "", fmt.Errorf("database is required")
	}

	stamp := backupAt.In(time.Local)
	if stamp.IsZero() {
		stamp = time.Now().In(time.Local)
	}
	dayDir := filepath.Join(w.dir, stamp.Format("2006-01-02"))
	if err := os.MkdirAll(dayDir, 0o700); err != nil {
		return "", fmt.Errorf("create backup directory: %w", err)
	}
	if err := os.Chmod(dayDir, 0o700); err != nil {
		return "", fmt.Errorf("restrict backup directory permissions: %w", err)
	}

	prefix := "database_"
	if !compress {
		prefix = "database_migration_"
	}
	fullPath := filepath.Join(dayDir, prefix+stamp.Format(backupTimeLayout)+".db")
	tempPath := fullPath + ".tmp"
	if err := w.copySQLiteDatabase(ctx, db, tempPath, compress); err != nil {
		return "", err
	}
	removeTemp := func(name string) {
		if removeErr := os.Remove(name); removeErr != nil && !os.IsNotExist(removeErr) {
			err = errors.Join(err, fmt.Errorf("remove temporary backup: %w", removeErr))
		}
	}
	defer removeTemp(tempPath)
	if compress {
		// 快照已归还源连接，校验、压缩和回读不再阻塞业务 writer。
		if err := verifySnapshot(ctx, tempPath); err != nil {
			return "", err
		}
		fullPath += ".gz"
		archive, err := os.CreateTemp(dayDir, ".backup-*.tmp")
		if err != nil {
			return "", fmt.Errorf("create gzip backup: %w", err)
		}
		defer removeTemp(archive.Name())
		if err := w.compressAndVerify(ctx, tempPath, archive); err != nil {
			return "", fmt.Errorf("compress and verify backup: %w", err)
		}
		tempPath = archive.Name()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := os.Rename(tempPath, fullPath); err != nil {
		return "", fmt.Errorf("finalize backup file: %w", err)
	}
	// 先持久化目录项再允许调用方删除上次备份；Windows 不支持目录 Sync。
	if compress && runtime.GOOS != "windows" {
		dir, err := os.Open(dayDir)
		if err != nil {
			return "", err
		}
		defer dir.Close()
		if err := dir.Sync(); err != nil {
			return "", fmt.Errorf("sync backup directory: %w", err)
		}
	}
	return fullPath, nil
}

// copySQLiteDatabase 在源连接上固定读快照，避免并发 inbox 写入使分步备份反复从头复制。
// 备份句柄先关闭，随后回滚只读事务并归还源连接；writer 池调用也沿用同一路径。
func (w *Writer) copySQLiteDatabase(ctx context.Context, sourceDB *sql.DB, destPath string, compress bool) (copyErr error) {
	var snapshot *os.File
	defer func() {
		if copyErr != nil && snapshot != nil {
			_ = os.Remove(destPath)
		}
	}()
	sourceConn, err := sourceDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("open source database connection: %w", err)
	}
	defer sourceConn.Close()

	readTx, err := sourceConn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("begin source backup snapshot: %w", err)
	}
	defer func() {
		if err := readTx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			copyErr = errors.Join(copyErr, fmt.Errorf("release source backup snapshot: %w", err))
		}
	}()
	// SQLite 的 BEGIN 是延迟事务；先读 schema 才会在 WAL 上钉住同一时刻的版本。
	var tableCount int
	if err := readTx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master`).Scan(&tableCount); err != nil {
		return fmt.Errorf("pin source backup snapshot: %w", err)
	}

	// 用已固定的 SQLite 视图计入 WAL 中尚未落回主文件的页面。
	var size uint64
	if err := readTx.QueryRowContext(ctx, `SELECT page_count * page_size FROM pragma_page_count, pragma_page_size`).Scan(&size); err != nil {
		return fmt.Errorf("measure backup snapshot: %w", err)
	}
	required := size
	if compress {
		required += gzipBudget(size)
	}
	if err := w.checkSpace(destPath, required); err != nil {
		return err
	}

	snapshot, err = os.OpenFile(destPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create backup snapshot: %w", err)
	}
	if err := snapshot.Close(); err != nil {
		return err
	}
	absolute, err := filepath.Abs(destPath)
	if err != nil {
		return err
	}
	destDB, err := sql.Open("sqlite3", helper.BuildSQLiteFileURI(absolute)+"?mode=rw")
	if err != nil {
		return fmt.Errorf("open backup database: %w", err)
	}
	defer destDB.Close()
	destConn, err := destDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("open backup database connection: %w", err)
	}
	defer destConn.Close()

	return sourceConn.Raw(func(sourceDriverConn any) error {
		sourceSQLite, ok := sourceDriverConn.(*sqlite3.SQLiteConn)
		if !ok {
			return fmt.Errorf("source database connection is not sqlite3")
		}
		return destConn.Raw(func(destDriverConn any) error {
			destSQLite, ok := destDriverConn.(*sqlite3.SQLiteConn)
			if !ok {
				return fmt.Errorf("backup database connection is not sqlite3")
			}
			backup, err := destSQLite.Backup("main", sourceSQLite, "main")
			if err != nil {
				return fmt.Errorf("start sqlite backup: %w", err)
			}
			var backupErr error
			for {
				if err := ctx.Err(); err != nil {
					backupErr = err
					break
				}
				done, err := backup.Step(100)
				if err != nil {
					backupErr = fmt.Errorf("copy sqlite backup: %w", err)
					break
				}
				if done {
					break
				}
			}
			if err := backup.Close(); err != nil {
				backupErr = errors.Join(backupErr, fmt.Errorf("close sqlite backup: %w", err))
			}
			return backupErr
		})
	})
}

// Cleanup 只在新备份已验证并发布后调用。用实际路径而非 mtime 判断保留对象，
// 避免时钟回拨、同日多次备份或旧文件被 touch 后误删刚发布的备份。
func Cleanup(dir string, retentionDays int, latest, migrationPath string) (int, error) {
	if strings.TrimSpace(dir) == "" || retentionDays <= 0 {
		return 0, nil
	}
	day, err := time.Parse("2006-01-02", filepath.Base(filepath.Dir(latest)))
	if err != nil {
		return 0, fmt.Errorf("invalid latest backup date: %w", err)
	}
	files, err := ListFiles(dir)
	if err != nil || len(files) == 0 {
		return 0, err
	}
	if !slices.Contains(files, latest) {
		return 0, fmt.Errorf("published database backup missing: %s", latest)
	}
	keepStart := day.AddDate(0, 0, 1-retentionDays).Format("2006-01-02")
	removed := 0
	for _, path := range files {
		dayDir := filepath.Dir(path)
		name := filepath.Base(path)
		if path == latest || name == filepath.Base(migrationPath) || filepath.Dir(dayDir) != filepath.Clean(dir) {
			continue
		}
		// 仅删除 Keeper 在日期目录中生成的定时文件；不递归删除用户文件或迁移备份。
		stamp, err := time.Parse("database_"+backupTimeLayout+".db", strings.TrimSuffix(name, ".gz"))
		if err != nil || stamp.Format("2006-01-02") != filepath.Base(dayDir) {
			continue
		}
		if retentionDays > 1 && filepath.Base(dayDir) >= keepStart {
			continue
		}
		if err := os.Remove(path); err != nil {
			return removed, fmt.Errorf("remove expired backup %s: %w", path, err)
		}
		removed++
		_ = os.Remove(dayDir) // 仅移除空目录。
	}
	return removed, nil
}

func ListFiles(dir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := strings.ToLower(d.Name())
		if d.Type().IsRegular() && (strings.HasSuffix(name, ".db") || strings.HasSuffix(name, ".db.gz")) {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}
