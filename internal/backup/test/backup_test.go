package test

import (
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cpa-usage-keeper/internal/backup"

	_ "github.com/mattn/go-sqlite3"
)

func TestWriterWriteDatabaseBacksUpSQLiteDatabase(t *testing.T) {
	root := t.TempDir()
	source := newSourceDatabase(t)
	source.SetMaxOpenConns(1) // 旧调用方仍可传入唯一 writer 池。
	if _, err := source.Exec(`INSERT INTO records (name) VALUES (?)`, "saved"); err != nil {
		t.Fatalf("insert row: %v", err)
	}
	writer := backup.NewWriter(root)
	backupAt := time.Date(2026, 4, 16, 12, 34, 56, 123456789, time.UTC)

	path, err := writer.WriteDatabase(context.Background(), source, backupAt)
	if err != nil {
		t.Fatalf("WriteDatabase returned error: %v", err)
	}

	if filepath.Dir(path) != filepath.Join(root, "2026-04-16") {
		t.Fatalf("unexpected backup directory: %s", path)
	}
	if !strings.HasSuffix(path, ".db.gz") || !strings.HasPrefix(filepath.Base(path), "database_") {
		t.Fatalf("unexpected backup file name: %s", filepath.Base(path))
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(path) {
		t.Fatalf("expected only the compressed backup, got %v, %v", entries, err)
	}
	backupDB := restoreBackup(t, path)
	var name string
	if err := backupDB.QueryRow(`SELECT name FROM records WHERE id = 1`).Scan(&name); err != nil {
		t.Fatalf("query backup row: %v", err)
	}
	if name != "saved" {
		t.Fatalf("expected backed up row name saved, got %q", name)
	}
}

func TestWriterWriteDatabaseRejectsInvalidSnapshotBeforePublication(t *testing.T) {
	source := newSourceDatabase(t)
	source.SetMaxOpenConns(1)
	writer := backup.NewWriter(t.TempDir())
	now := time.Date(2026, 4, 16, 12, 0, 0, 0, time.Local)
	if _, err := source.Exec(`INSERT INTO records(name) VALUES ('saved')`); err != nil {
		t.Fatal(err)
	}
	previous, err := writer.WriteDatabase(t.Context(), source, now)
	if err != nil {
		t.Fatal(err)
	}
	// SQLite 在线复制能成功，但独立打开快照后的 quick_check 必须拒绝坏数据。
	if _, err := source.Exec(`CREATE TABLE invalid(v INTEGER);
		PRAGMA writable_schema=ON;
		UPDATE sqlite_master SET rootpage=(SELECT rootpage FROM sqlite_master WHERE name='records') WHERE name='invalid';
		PRAGMA writable_schema=OFF`); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.WriteDatabase(t.Context(), source, now.Add(time.Hour)); err == nil || !strings.Contains(err.Error(), "verify SQLite snapshot") {
		t.Fatalf("expected SQLite integrity rejection, got %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(previous))
	if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(previous) {
		t.Fatalf("expected only the previous backup, got %v, %v", entries, err)
	}
	var name string
	if err := restoreBackup(t, previous).QueryRow("SELECT name FROM records").Scan(&name); err != nil || name != "saved" {
		t.Fatalf("failed to restore previous backup: %q, %v", name, err)
	}
}

func TestWriterWriteDatabaseUsesLocalDateDirectory(t *testing.T) {
	previousLocal := time.Local
	time.Local = time.FixedZone("Test/Local", 8*60*60)
	t.Cleanup(func() { time.Local = previousLocal })
	root := t.TempDir()
	source := newSourceDatabase(t)
	writer := backup.NewWriter(root)
	backupAt := time.Date(2026, 4, 15, 20, 0, 0, 0, time.UTC)

	path, err := writer.WriteDatabase(context.Background(), source, backupAt)
	if err != nil {
		t.Fatalf("WriteDatabase returned error: %v", err)
	}
	if filepath.Dir(path) != filepath.Join(root, "2026-04-16") {
		t.Fatalf("expected local backup date directory 2026-04-16, got %s", path)
	}
}

func TestWriterWriteDatabaseRestrictsBackupPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission bits are not meaningful on Windows")
	}
	root := t.TempDir()
	source := newSourceDatabase(t)
	writer := backup.NewWriter(root)
	backupAt := time.Date(2026, 4, 16, 12, 34, 56, 0, time.UTC)

	path, err := writer.WriteDatabase(context.Background(), source, backupAt)
	if err != nil {
		t.Fatalf("WriteDatabase returned error: %v", err)
	}

	dayDirInfo, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatalf("stat backup day directory: %v", err)
	}
	if mode := dayDirInfo.Mode().Perm(); mode != 0o700 {
		t.Fatalf("expected backup day directory mode 0700, got %o", mode)
	}

	fileInfo, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat backup file: %v", err)
	}
	if mode := fileInfo.Mode().Perm(); mode != 0o600 {
		t.Fatalf("expected backup file mode 0600, got %o", mode)
	}
}

func TestWriterWriteDatabaseHonorsCanceledContext(t *testing.T) {
	root := t.TempDir()
	source := newSourceDatabase(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := backup.NewWriter(root).WriteDatabase(ctx, source, time.Date(2026, 4, 16, 12, 0, 0, 0, time.UTC))
	if err == nil {
		t.Fatal("expected canceled context error")
	}
	files, listErr := backup.ListFiles(root)
	if listErr != nil {
		t.Fatalf("ListFiles returned error: %v", listErr)
	}
	if len(files) != 0 {
		t.Fatalf("expected no finalized backup files after cancellation, got %+v", files)
	}
}

func TestWriterWriteDatabaseFromReadOnlyPoolFinishesDuringWrites(t *testing.T) {
	root := t.TempDir()
	sourcePath := filepath.Join(root, "source.db")
	writerDB := openTestSQLiteDB(t, sourcePath)
	if _, err := writerDB.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		t.Fatal(err)
	}
	if _, err := writerDB.Exec(`CREATE TABLE records (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := writerDB.Exec(`INSERT INTO records (name) VALUES ('before')`); err != nil {
		t.Fatal(err)
	}
	if _, err := writerDB.Exec(`CREATE TABLE padding (body BLOB NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := writerDB.Exec(`INSERT INTO padding (body) VALUES (zeroblob(33554432))`); err != nil {
		t.Fatal(err)
	}
	readerDB := openReadOnlySQLiteDB(t, sourcePath)
	readerDB.SetMaxOpenConns(1)

	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	type result struct {
		path string
		err  error
	}
	backupResult := make(chan result, 1)
	backupDone := make(chan struct{})
	go func() {
		path, err := backup.NewWriter(filepath.Join(root, "backups")).WriteDatabase(ctx, readerDB, time.Now())
		backupResult <- result{path, err}
		close(backupDone)
	}()

	// 等备份实际占用只读池后持续提交小写入，验证复制不会被外部写入反复重启。
	for readerDB.Stats().InUse == 0 {
		select {
		case <-backupDone:
			t.Fatal("backup finished before read-only source connection was observed")
		case <-ctx.Done():
			t.Fatal("backup did not acquire the read-only connection")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	var committed atomic.Int64
	stopWrites := make(chan struct{})
	writesDone := make(chan struct{})
	go func() {
		defer close(writesDone)
		for n := 0; ; n++ {
			select {
			case <-stopWrites:
				return
			default:
			}
			if _, err := writerDB.ExecContext(ctx, `INSERT INTO records (name) VALUES (?)`, fmt.Sprintf("during-%d", n)); err == nil {
				committed.Add(1)
			}
			time.Sleep(250 * time.Microsecond)
		}
	}()
	backupOutcome := <-backupResult
	close(stopWrites)
	<-writesDone
	if backupOutcome.err != nil {
		t.Fatalf("backup did not finish during concurrent writes: %v", backupOutcome.err)
	}
	if committed.Load() == 0 {
		t.Fatal("writer did not commit while backup used the separate reader pool")
	}
	backupDB := restoreBackup(t, backupOutcome.path)
	var count, paddingLength int
	if err := backupDB.QueryRow(`SELECT count(*) FROM records`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if err := backupDB.QueryRow(`SELECT length(body) FROM padding`).Scan(&paddingLength); err != nil {
		t.Fatal(err)
	}
	if count < 1 || count > int(committed.Load())+1 || paddingLength != 33554432 {
		t.Fatalf("incomplete backup: count=%d, writes=%d, padding=%d", count, committed.Load(), paddingLength)
	}
	var integrity string
	if err := backupDB.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("backup integrity = %q, %v", integrity, err)
	}
}

func TestWriterWriteDatabaseReleasesReadSnapshotOnFailure(t *testing.T) {
	root := t.TempDir()
	sourcePath := filepath.Join(root, "source.db")
	writerDB := openTestSQLiteDB(t, sourcePath)
	if _, err := writerDB.Exec(`CREATE TABLE records (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	readerDB := openReadOnlySQLiteDB(t, sourcePath)
	readerDB.SetMaxOpenConns(1)
	stamp := time.Date(2026, 4, 16, 12, 34, 56, 0, time.Local)
	backupRoot := filepath.Join(root, "backups")
	tempPath := filepath.Join(backupRoot, "2026-04-16", "database_20260416T123456.000000000.db.tmp")
	if err := os.MkdirAll(tempPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tempPath, "keep"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := backup.NewWriter(backupRoot).WriteDatabase(context.Background(), readerDB, stamp); err == nil {
		t.Fatal("expected destination open failure")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var count int
	if err := readerDB.QueryRowContext(ctx, `SELECT count(*) FROM records`).Scan(&count); err != nil {
		t.Fatalf("read-only connection was not released: %v", err)
	}
	if _, err := writerDB.ExecContext(ctx, `INSERT INTO records (name) VALUES ('after failure')`); err != nil {
		t.Fatalf("read transaction was not released: %v", err)
	}
}

func TestWriterWriteDatabaseCancellationReleasesReadConnection(t *testing.T) {
	root := t.TempDir()
	sourcePath := filepath.Join(root, "source.db")
	writerDB := openTestSQLiteDB(t, sourcePath)
	if _, err := writerDB.Exec(`CREATE TABLE records (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	readerDB := openReadOnlySQLiteDB(t, sourcePath)
	readerDB.SetMaxOpenConns(1)
	writerConn, err := writerDB.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer writerConn.Close()
	if _, err := writerConn.ExecContext(context.Background(), `BEGIN EXCLUSIVE`); err != nil {
		t.Fatal(err)
	}
	defer writerConn.ExecContext(context.Background(), `ROLLBACK`)
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	backupRoot := filepath.Join(root, "backups")
	go func() {
		_, err := backup.NewWriter(backupRoot).WriteDatabase(ctx, readerDB, time.Now())
		finished <- err
	}()
	deadline := time.After(2 * time.Second)
	for readerDB.Stats().InUse == 0 {
		select {
		case <-deadline:
			t.Fatal("backup did not acquire read-only connection")
		default:
			time.Sleep(time.Millisecond)
		}
	}
	cancel()
	if _, err := writerConn.ExecContext(context.Background(), `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("backup cancellation = %v, want context canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("backup did not stop after cancellation")
	}
	checkCtx, checkCancel := context.WithTimeout(context.Background(), time.Second)
	defer checkCancel()
	var count int
	if err := readerDB.QueryRowContext(checkCtx, `SELECT count(*) FROM records`).Scan(&count); err != nil {
		t.Fatalf("read-only pool remained occupied after cancellation: %v", err)
	}
}

func TestWriterWriteDatabaseValidatesInputs(t *testing.T) {
	if _, err := backup.NewWriter("").WriteDatabase(context.Background(), openTestSQLiteDB(t, filepath.Join(t.TempDir(), "source.db")), time.Now()); err == nil || !strings.Contains(err.Error(), "backup directory is required") {
		t.Fatalf("expected backup directory error, got %v", err)
	}
	if _, err := backup.NewWriter(t.TempDir()).WriteDatabase(context.Background(), nil, time.Now()); err == nil || !strings.Contains(err.Error(), "database is required") {
		t.Fatalf("expected database required error, got %v", err)
	}
}

func TestCleanupRetention(t *testing.T) {
	for _, tc := range []struct {
		name      string
		retention int
		remaining []int
	}{
		{"disabled", 0, []int{0, 1, 2, 3, 4}},
		{"latest only, including same day", 1, []int{4}},
		{"three local days inclusive", 3, []int{1, 2, 3, 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			files := []string{
				"2026-04-13/database_20260413T235959.000000000.db.gz",
				"2026-04-14/database_20260414T000000.000000000.db",
				"2026-04-16/database_20260416T010000.000000000.db",
				"2026-04-16/database_20260416T020000.000000000.db.gz",
				"2026-04-16/database_20260416T030000.000000000.db.gz",
			}
			protected := []string{
				"2026-04-10/database_20260410T010000.000000000.db",
				"2026-04-10/database_migration_20260410T020000.000000000.db",
				"2026-04-10/manual.db",
			}
			for _, path := range slices.Concat(files, protected) {
				path = filepath.Join(root, path)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("backup"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			removed, err := backup.Cleanup(root, tc.retention, filepath.Join(root, files[4]), filepath.Join(root, protected[0]))
			if err != nil || removed != len(files)-len(tc.remaining) {
				t.Fatalf("Cleanup = %d, %v", removed, err)
			}
			want := []string{}
			for _, path := range protected {
				want = append(want, filepath.Join(root, path))
			}
			for _, i := range tc.remaining {
				want = append(want, filepath.Join(root, files[i]))
			}
			got, err := backup.ListFiles(root)
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("remaining files = %v, %v; want %v", got, err, want)
			}
		})
	}
}

func TestListFilesReturnsDatabaseBackups(t *testing.T) {
	root := t.TempDir()
	dayDir := filepath.Join(root, "2026-04-16")
	if err := os.MkdirAll(dayDir, 0o700); err != nil {
		t.Fatalf("create day dir: %v", err)
	}
	databasePath := filepath.Join(dayDir, "database.db")
	if err := os.WriteFile(databasePath, []byte("db"), 0o600); err != nil {
		t.Fatalf("write db backup: %v", err)
	}
	for _, name := range []string{"database.db.gz", "database.db.tmp", "database.db.gz.tmp", "snapshot.json"} {
		if err := os.WriteFile(filepath.Join(dayDir, name), []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	files, err := backup.ListFiles(root)
	if err != nil {
		t.Fatalf("ListFiles returned error: %v", err)
	}
	if !slices.Equal(files, []string{databasePath, databasePath + ".gz"}) {
		t.Fatalf("expected only finalized database backups, got %+v", files)
	}
}

func TestCleanupIgnoresMissingDirectory(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing")
	removed, err := backup.Cleanup(root, 30, filepath.Join(root, "2026-04-16", "database_20260416T030000.000000000.db.gz"), "")
	if err != nil {
		t.Fatalf("Cleanup returned error: %v", err)
	}
	if removed != 0 {
		t.Fatalf("expected 0 removed directories, got %d", removed)
	}
}

func restoreBackup(t *testing.T, path string) *sql.DB {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	reader, err := gzip.NewReader(file)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	restored := filepath.Join(t.TempDir(), "app.db")
	out, err := os.Create(restored)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, reader); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	return openReadOnlySQLiteDB(t, restored)
}

func openTestSQLiteDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newSourceDatabase(t *testing.T) *sql.DB {
	t.Helper()
	db := openTestSQLiteDB(t, filepath.Join(t.TempDir(), "source.db"))
	if _, err := db.Exec(`CREATE TABLE records (id INTEGER PRIMARY KEY, name TEXT NOT NULL)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	return db
}

func openReadOnlySQLiteDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	return openTestSQLiteDB(t, "file:"+path+"?mode=ro&_query_only=1&_busy_timeout=5000")
}
