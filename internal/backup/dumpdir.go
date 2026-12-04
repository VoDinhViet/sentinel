package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"sentinel/internal/config"
	"sentinel/internal/engine"
	"sentinel/internal/restic"
	"sentinel/internal/store"
	"sentinel/internal/termtext"
)

// DumpDirName is the repository a run into the dump directory is recorded under, so its alerts,
// history and `status` line sit next to the ones of the restic repositories of the job.
const DumpDirName = "dump_dir"

const (
	dayLayout       = "2006-01-02"
	partialSuffix   = ".partial"
	mysqlDumpFooter = "-- Dump completed" // the last comment mysqldump writes: its absence means a cut dump
	dumpTailBytes   = 4096
)

// dumpFile is a dump written to the dump directory. Its content is the stream the dump tool wrote:
// gzipped says the file holds it compressed by Sentinel (a MySQL dump, which is plain SQL), so restic
// gets it back with `gzip -dc`.
type dumpFile struct {
	path    string
	gzipped bool
}

// readCommand is the argv that writes the dump to stdout again, for restic to read instead of
// running the dump tool a second time. It is nil when the tool for it is not installed: restic then
// runs the dump itself, as it does without a dump directory.
func (f dumpFile) readCommand() []string {
	tool := "cat"
	args := []string{f.path}
	if f.gzipped {
		tool, args = "gzip", []string{"-dc", f.path}
	}
	bin, err := exec.LookPath(tool)
	if err != nil {
		return nil
	}
	return append([]string{bin}, args...)
}

// runDumpDir writes the dump of a database job as a file in the dump directory, <path>/<day>/<job>/,
// and removes the dated folders of the job that are beyond keep. The file is the run's result; the
// dump it holds is read again for the restic repositories of the job, so the database is dumped once.
func (r *Runner) runDumpDir(ctx context.Context, job *config.Job) (store.BackupRun, *dumpFile) {
	run := store.BackupRun{Job: job.Name, Repository: DumpDirName, StartedAt: r.now()}
	logger := slog.With("job", job.Name, "repository", DumpDirName)
	logger.Info("backup started")
	fail := func(err error) (store.BackupRun, *dumpFile) {
		run.FinishedAt, run.Error = r.now(), err.Error()
		logger.Error("backup failed", "error", err)
		return run, nil
	}

	dbEngine, ok := engine.For(job.Type)
	if !ok {
		return fail(fmt.Errorf("unsupported backup type %q", job.Type))
	}
	dump, err := dbEngine.Dump(job)
	if err != nil {
		return fail(err)
	}
	if dump.Cleanup != nil {
		defer dump.Cleanup()
	}
	location, err := r.Config.DumpDir.Location()
	if err != nil {
		return fail(err)
	}
	jobDir := safeFileName(job.Name)
	dir := filepath.Join(r.Config.DumpDir.Path, run.StartedAt.In(location).Format(dayLayout), jobDir)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fail(fmt.Errorf("create dump folder: %w", err))
	}
	fileName := safeFileName(filepath.Base(dump.Filename))
	spec := dumpSpec{Tool: filepath.Base(dump.Command[0]), Argv: dump.Command, Env: append(restic.InheritedEnv(r.Config.EnvRefs), dump.Env...), Path: filepath.Join(dir, fileName)}
	if strings.HasSuffix(fileName, ".sql") { // MySQL writes plain SQL: compress it, and check it ends the way a whole dump does
		spec.Path += ".gz"
		spec.Gzip, spec.Footer = true, mysqlDumpFooter
	}
	if r.Config.Resources.Priority != config.PriorityNormal {
		spec.Argv = restic.WithLowPriority(spec.Argv)
	}

	var estimate int64
	if r.Store != nil {
		estimate, _, _ = r.Store.LastBackupSize(ctx, job.Name, DumpDirName)
	}
	ctx, stop := context.WithCancel(ctx) // the user may stop this backup: see RequestStop
	defer stop()
	progressDir := ""
	if r.Config.StorePath != "" {
		progressDir = ProgressDir(r.Config.StorePath)
	}
	progress := newTracker(progressDir, job.Name, DumpDirName, estimate, job.Timeout, r.now, r.OnProgress, stop)
	defer progress.finish()
	var rawBytes atomic.Int64
	stopReporting := reportEvery(2*time.Second, func() { progress.status(restic.Status{BytesDone: rawBytes.Load()}) })
	fileBytes, err := writeDump(ctx, spec, &rawBytes)
	stopReporting()
	if err != nil {
		if progress.stopped.Load() {
			return fail(errors.New(Stopped))
		}
		return fail(err)
	}

	run.Success, run.BytesAdded, run.TotalBytes = true, fileBytes, rawBytes.Load()
	progress.phase(PhaseRetention)
	if removed, err := pruneDumpDir(r.Config.DumpDir.Path, jobDir, r.Config.DumpDir.Kept()); err != nil {
		// The new file is safe, so the backup counts as successful; Error carries the cleanup failure.
		run.Error = fmt.Sprintf("retention failed: %v", err)
		logger.Error("retention failed", "file", spec.Path, "error", err)
	} else if removed > 0 {
		logger.Info("old dumps removed", "folders", removed, "kept", r.Config.DumpDir.Kept())
	}
	run.FinishedAt = r.now()
	logger.Info("backup finished", "file", spec.Path, "bytes", fileBytes, "dump_bytes", run.TotalBytes,
		"duration", run.FinishedAt.Sub(run.StartedAt).Round(time.Second))
	return run, &dumpFile{path: spec.Path, gzipped: spec.Gzip}
}

// reportEvery calls report every interval from another goroutine until the function it returns is called.
func reportEvery(interval time.Duration, report func()) (stop func()) {
	done, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				report()
			}
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

// dumpSpec is one dump to write to a file.
type dumpSpec struct {
	Tool      string // the name of the dump tool, for messages
	Argv, Env []string
	Path      string // the final path; the dump is written to Path+".partial" first
	Gzip      bool   // compress what the tool writes
	// Footer, when set, must be in the last bytes the tool writes, or the dump is taken as cut.
	Footer string
}

// writeDump runs the dump tool and writes what it writes to spec.Path, through a temporary file that is
// renamed only when the tool succeeded and the dump looks whole, so the folder never holds half a dump.
// rawBytes counts the bytes of the dump itself (before compression) while it runs. It returns the size
// of the file.
func writeDump(ctx context.Context, spec dumpSpec, rawBytes *atomic.Int64) (int64, error) {
	partial := spec.Path + partialSuffix
	file, err := os.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o640)
	if err != nil {
		return 0, fmt.Errorf("create dump file: %w", err)
	}
	complete := false
	defer func() {
		if !complete {
			_ = file.Close()       // the dump already failed: that error is the one to report
			_ = os.Remove(partial) // best effort: a stale .partial is overwritten by the next run
		}
	}()

	onDisk := &countWriter{w: file}
	var sink io.Writer = onDisk
	var compressor *gzip.Writer
	if spec.Gzip {
		compressor = gzip.NewWriter(onDisk)
		sink = compressor
	}
	dumpEnd := &tailWriter{w: sink, max: dumpTailBytes, total: rawBytes}
	var stderr tailWriter
	stderr.max = dumpTailBytes

	cmd := exec.CommandContext(ctx, spec.Argv[0], spec.Argv[1:]...)
	cmd.Env = spec.Env
	cmd.Stdout, cmd.Stderr = dumpEnd, &stderr
	// On cancel ask the tool to stop, so it can finish what it is doing.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 30 * time.Second
	if err := cmd.Run(); err != nil {
		return 0, dumpError(ctx, spec.Tool, err, stderr.Bytes())
	}
	if rawBytes.Load() == 0 {
		return 0, fmt.Errorf("%s wrote nothing", spec.Tool)
	}
	if spec.Footer != "" && !bytes.Contains(dumpEnd.Bytes(), []byte(spec.Footer)) {
		return 0, fmt.Errorf("%s wrote a dump that does not end with %q: it was cut short", spec.Tool, spec.Footer)
	}
	if compressor != nil {
		if err := compressor.Close(); err != nil {
			return 0, fmt.Errorf("compress dump: %w", err)
		}
	}
	if err := file.Sync(); err != nil {
		return 0, fmt.Errorf("write dump file: %w", err)
	}
	if err := file.Close(); err != nil {
		return 0, fmt.Errorf("write dump file: %w", err)
	}
	if err := os.Rename(partial, spec.Path); err != nil {
		return 0, fmt.Errorf("finish dump file: %w", err)
	}
	complete = true
	syncDir(filepath.Dir(spec.Path))
	return onDisk.n, nil
}

// syncDir makes the rename durable. It is best effort: the file is already in place.
func syncDir(dir string) {
	folder, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = folder.Sync()
	_ = folder.Close()
}

// dumpError says why a dump tool failed: how it ended and the last line it wrote to stderr, with
// secrets removed, since the message goes to alerts and logs.
func dumpError(ctx context.Context, tool string, err error, stderr []byte) error {
	reason := lastLine(stderr)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if reason == "" {
		return fmt.Errorf("%s: %w", tool, err)
	}
	return fmt.Errorf("%s: %w (%s)", tool, err, reason)
}

// lastLine is the last non-empty line of text, cleaned for a terminal and redacted.
func lastLine(text []byte) string {
	lines := strings.Split(strings.TrimSpace(string(text)), "\n")
	return termtext.Clean(restic.Redact(strings.TrimSpace(lines[len(lines)-1])))
}

// countWriter counts the bytes that reach w.
type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(data []byte) (int, error) {
	written, err := c.w.Write(data)
	c.n += int64(written)
	return written, err
}

// tailWriter passes everything on to w (when set), counts it in total (when set) and keeps the last
// max bytes, which is where a dump tool says whether it finished.
type tailWriter struct {
	w     io.Writer
	max   int
	total *atomic.Int64
	buf   []byte
}

func (t *tailWriter) Write(data []byte) (int, error) {
	if t.total != nil {
		t.total.Add(int64(len(data)))
	}
	if len(data) >= t.max {
		t.buf = append(t.buf[:0], data[len(data)-t.max:]...)
	} else {
		t.buf = append(t.buf, data...)
		if len(t.buf) > 2*t.max {
			t.buf = append(t.buf[:0], t.buf[len(t.buf)-t.max:]...)
		}
	}
	if t.w == nil {
		return len(data), nil
	}
	return t.w.Write(data)
}

// Bytes are the last max bytes written.
func (t *tailWriter) Bytes() []byte {
	if len(t.buf) > t.max {
		return t.buf[len(t.buf)-t.max:]
	}
	return t.buf
}

// pruneDumpDir removes the dated folders of a job beyond the newest keep, and a dated folder that is
// left empty. Only <root>/<YYYY-MM-DD>/<jobDir> is ever removed; anything else in root stays. A dated
// folder counts only when it holds a finished dump (not just a .partial file), so a failing job does
// not push out its last good one. It returns how many job folders it removed.
func pruneDumpDir(root, jobDir string, keep int) (int, error) {
	days, err := os.ReadDir(root)
	if err != nil {
		return 0, err
	}
	var withDump []string
	for _, day := range days {
		if _, err := time.Parse(dayLayout, day.Name()); err != nil || !day.IsDir() {
			continue
		}
		if hasFinishedDump(filepath.Join(root, day.Name(), jobDir)) {
			withDump = append(withDump, day.Name())
		}
	}
	slices.Sort(withDump) // YYYY-MM-DD sorts by date
	if len(withDump) <= keep {
		return 0, nil
	}
	var errs []error
	removed := 0
	for _, day := range withDump[:len(withDump)-keep] {
		if err := os.RemoveAll(filepath.Join(root, day, jobDir)); err != nil {
			errs = append(errs, err)
			continue
		}
		removed++
		_ = os.Remove(filepath.Join(root, day)) // only succeeds when no other job left something in it
	}
	return removed, errors.Join(errs...)
}

// hasFinishedDump says dir holds a dump that was written to the end.
func hasFinishedDump(dir string) bool {
	files, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(files, func(file os.DirEntry) bool {
		return file.Type().IsRegular() && !strings.HasSuffix(file.Name(), partialSuffix)
	})
}
