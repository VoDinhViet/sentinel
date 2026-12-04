package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sentinel/internal/config"
)

// fakeDumpTool puts an executable of this name first in PATH for the test.
func fakeDumpTool(t *testing.T, name, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// dumpDirRunner is a runner whose only repository is a fake restic that records its arguments.
func dumpDirRunner(t *testing.T, timezone string) (runner *Runner, dumps, resticArgs string) {
	t.Helper()
	bin, argsFile, _ := fakeRestic(t, `{"message_type":"summary","snapshot_id":"abcdef123456"}`, 0)
	dumps = t.TempDir()
	runner = &Runner{
		Config: &config.Config{
			ServerName:   "h",
			Repositories: map[string]config.Repository{"r": {URL: "/repo", Password: "p"}},
			DumpDir:      config.DumpDir{Path: dumps, Timezone: timezone},
		},
		Bin: bin,
		Now: func() time.Time { return time.Date(2026, 12, 4, 20, 0, 0, 0, time.UTC) },
	}
	return runner, dumps, argsFile
}

func mysqlDumpJob() *config.Job {
	return &config.Job{
		Name: "mysql-shop", Type: config.JobMySQL, Timeout: time.Minute, Repositories: []string{"r"},
		MySQL: &config.MySQL{Host: "db.local", Port: 3306, User: "app", Password: "pw", Database: "shop"},
	}
}

func gunzipFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("%s is not gzip: %v", path, err)
	}
	var plain bytes.Buffer
	if _, err := plain.ReadFrom(reader); err != nil {
		t.Fatal(err)
	}
	return plain.String()
}

func TestDumpDirWritesAMySQLDumpOnceForBothDestinations(t *testing.T) {
	fakeDumpTool(t, "mariadb-dump", `[ "$1" = "--version" ] && { echo "mariadb-dump from 10.6"; exit 0; }
echo "-- MariaDB dump"; echo "INSERT INTO t VALUES (1);"; echo "-- Dump completed on 2026-12-04"`)
	runner, dumps, resticArgs := dumpDirRunner(t, "Asia/Ho_Chi_Minh")
	if _, err := time.LoadLocation("Asia/Ho_Chi_Minh"); err != nil {
		t.Skip("no time zone database")
	}
	runs := runner.Run(context.Background(), mysqlDumpJob())

	if len(runs) != 2 || runs[0].Repository != DumpDirName || runs[1].Repository != "r" {
		t.Fatalf("want a dump_dir run then one for r, got %+v", runs)
	}
	for _, run := range runs {
		if !run.Success {
			t.Fatalf("run failed: %+v", run)
		}
	}
	// 20:00 UTC on 4 December is already 5 December in Vietnam: the folder is named for that day.
	file := filepath.Join(dumps, "2026-12-05", "mysql-shop", "shop.sql.gz")
	if got := gunzipFile(t, file); !strings.Contains(got, "INSERT INTO t") || !strings.Contains(got, "-- Dump completed") {
		t.Errorf("dump in file = %q", got)
	}
	if runs[0].BytesAdded <= 0 || runs[0].TotalBytes <= 0 || runs[0].SnapshotID != "" {
		t.Errorf("dump_dir run = %+v", runs[0])
	}
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o640 {
		t.Errorf("file mode = %v, %v", info, err)
	}
	if _, err := os.Stat(file + partialSuffix); !os.IsNotExist(err) {
		t.Error("the .partial file was left behind")
	}
	args, _ := os.ReadFile(resticArgs)
	if !strings.Contains(string(args), "--stdin-filename shop.sql") || !strings.Contains(string(args), "gzip -dc "+file) ||
		strings.Contains(string(args), "mariadb-dump") {
		t.Errorf("restic must read the written file, not dump again: %s", args)
	}
}

func TestDumpDirKeepsAPostgresDumpAsTheToolWroteIt(t *testing.T) {
	fakeDumpTool(t, "pg_dump", `printf 'PGDMP-custom-format'`)
	runner, dumps, resticArgs := dumpDirRunner(t, "UTC")
	job := &config.Job{
		Name: "pg-shop", Type: config.JobPostgres, Timeout: time.Minute, Repositories: []string{"r"},
		Postgres: &config.Postgres{Host: "db.local", Port: 5432, User: "app", Password: "pw", Database: "shop"},
	}
	runs := runner.Run(context.Background(), job)
	if !runs[0].Success || !runs[1].Success {
		t.Fatalf("runs = %+v", runs)
	}
	file := filepath.Join(dumps, "2026-12-04", "pg-shop", "shop.dump")
	if raw, err := os.ReadFile(file); err != nil || string(raw) != "PGDMP-custom-format" {
		t.Errorf("file = %q, %v", raw, err)
	}
	if args, _ := os.ReadFile(resticArgs); !strings.Contains(string(args), "cat "+file) {
		t.Errorf("restic must read the file with cat: %s", args)
	}
}

func TestDumpDirFailureLeavesNoFileAndResticStillDumpsItself(t *testing.T) {
	fakeDumpTool(t, "mariadb-dump", `[ "$1" = "--version" ] && { echo "mariadb-dump from 10.6"; exit 0; }
echo "-- partial"; echo "mariadb-dump: Got error: 1045 password=hunter2" >&2; exit 2`)
	runner, dumps, resticArgs := dumpDirRunner(t, "UTC")
	runs := runner.Run(context.Background(), mysqlDumpJob())

	if runs[0].Success || !strings.Contains(runs[0].Error, "Got error: 1045") || strings.Contains(runs[0].Error, "hunter2") {
		t.Errorf("the failed dump must say why, without the secret: %+v", runs[0])
	}
	if !runs[1].Success {
		t.Errorf("the restic backup must not be lost when the dump directory fails: %+v", runs[1])
	}
	var left []string
	_ = filepath.Walk(dumps, func(path string, info os.FileInfo, err error) error {
		if err == nil && info.Mode().IsRegular() {
			left = append(left, path)
		}
		return nil
	})
	if len(left) != 0 {
		t.Errorf("a failed dump left files: %v", left)
	}
	if args, _ := os.ReadFile(resticArgs); !strings.Contains(string(args), "-- mariadb-dump") {
		t.Errorf("restic should run the dump tool itself: %s", args)
	}
}

func TestDumpDirRejectsADumpThatWasCutShort(t *testing.T) {
	fakeDumpTool(t, "mariadb-dump", `[ "$1" = "--version" ] && { echo "mariadb-dump from 10.6"; exit 0; }
echo "INSERT INTO t VALUES (1);"`)
	runner, dumps, _ := dumpDirRunner(t, "UTC")
	runs := runner.Run(context.Background(), mysqlDumpJob())
	if runs[0].Success || !strings.Contains(runs[0].Error, "cut short") {
		t.Fatalf("a dump without its closing line must fail: %+v", runs[0])
	}
	if _, err := os.Stat(filepath.Join(dumps, "2026-12-04", "mysql-shop", "shop.sql.gz")); !os.IsNotExist(err) {
		t.Error("a cut dump must not stay as a finished file")
	}
}

func TestDumpDirLeavesFileJobsAlone(t *testing.T) {
	runner, dumps, _ := dumpDirRunner(t, "UTC")
	job := &config.Job{Name: "site", Type: config.JobFiles, Paths: []string{"/x"}, Timeout: time.Minute, Repositories: []string{"r"}}
	runs := runner.Run(context.Background(), job)
	if len(runs) != 1 || runs[0].Repository != "r" {
		t.Fatalf("a files job has no dump to write: %+v", runs)
	}
	if entries, _ := os.ReadDir(dumps); len(entries) != 0 {
		t.Errorf("dump dir not empty: %v", entries)
	}
}

func TestDumpDirWithoutRepositoriesStillWritesTheFile(t *testing.T) {
	fakeDumpTool(t, "pg_dump", `printf 'PGDMP'`)
	runner, dumps, _ := dumpDirRunner(t, "UTC")
	job := &config.Job{
		Name: "pg-shop", Type: config.JobPostgres, Timeout: time.Minute,
		Postgres: &config.Postgres{Host: "h", Port: 5432, User: "u", Database: "shop"},
	}
	runs := runner.Run(context.Background(), job)
	if len(runs) != 1 || !runs[0].Success {
		t.Fatalf("runs = %+v", runs)
	}
	if _, err := os.Stat(filepath.Join(dumps, "2026-12-04", "pg-shop", "shop.dump")); err != nil {
		t.Error(err)
	}
}

// day makes <root>/<day>/<job>/<file>.
func day(t *testing.T, root, name, job, file string) {
	t.Helper()
	dir := filepath.Join(root, name, job)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
}

func TestPruneDumpDirKeepsTheNewestFoldersOfEachJob(t *testing.T) {
	root := t.TempDir()
	for i := 1; i <= 5; i++ {
		name := time.Date(2026, 11, i, 0, 0, 0, 0, time.UTC).Format(dayLayout)
		day(t, root, name, "a", "a.sql.gz")
		day(t, root, name, "b", "b.dump")
	}
	day(t, root, "notes", "a", "keep.me") // not a dated folder
	if err := os.WriteFile(filepath.Join(root, "README.txt"), []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}

	removed, err := pruneDumpDir(root, "a", 2)
	if err != nil || removed != 3 {
		t.Fatalf("removed %d, %v", removed, err)
	}
	for i := 1; i <= 5; i++ {
		name := time.Date(2026, 11, i, 0, 0, 0, 0, time.UTC).Format(dayLayout)
		_, errA := os.Stat(filepath.Join(root, name, "a"))
		_, errB := os.Stat(filepath.Join(root, name, "b"))
		if wantA := i > 3; (errA == nil) != wantA {
			t.Errorf("day %s job a present = %v, want %v", name, errA == nil, wantA)
		}
		if errB != nil {
			t.Errorf("day %s: another job's folder must stay: %v", name, errB)
		}
	}
	for _, path := range []string{filepath.Join(root, "notes", "a", "keep.me"), filepath.Join(root, "README.txt")} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("%s must not be touched: %v", path, err)
		}
	}
}

func TestPruneDumpDirDropsEmptiedDaysAndCountsOnlyFinishedDumps(t *testing.T) {
	root := t.TempDir()
	day(t, root, "2026-11-01", "a", "a.sql.gz")
	day(t, root, "2026-11-02", "a", "a.sql.gz")
	day(t, root, "2026-11-03", "a", "a.sql.gz.partial") // a failed run's leftover: not a dump to keep
	removed, err := pruneDumpDir(root, "a", 1)
	if err != nil || removed != 1 {
		t.Fatalf("removed %d, %v", removed, err)
	}
	if _, err := os.Stat(filepath.Join(root, "2026-11-01")); !os.IsNotExist(err) {
		t.Error("the emptied day should be gone")
	}
	if _, err := os.Stat(filepath.Join(root, "2026-11-02", "a", "a.sql.gz")); err != nil {
		t.Errorf("the newest finished dump must stay: %v", err)
	}
}

func TestLastLineRedactsSecrets(t *testing.T) {
	got := lastLine([]byte("starting\nconnect mongodb://admin:s3cret@db.local:27017 failed\n"))
	if strings.Contains(got, "s3cret") || !strings.Contains(got, "failed") {
		t.Errorf("lastLine = %q", got)
	}
}
