package immichgo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	MaxRetainedCacheLogs      = 10
	MaxRetainedCacheLogBytes  = 50 * 1024 * 1024 // 50 MiB
	maxCapturedOutputPerBatch = 16 * 1024 * 1024 // bound in-memory parse buffer
)

var (
	primaryUploadedRe   = regexp.MustCompile(`(?i)uploaded successfully\s*:\s*([0-9]+)`)
	progressUploadedRe  = regexp.MustCompile(`(?i)\buploaded\s+([0-9]+)\b`)
	legacyImportedRe    = regexp.MustCompile(`(?i)\b([0-9]+)\s+(?:uploaded|added|imported|new)\b`)
)

// Runner executes immich-go upload commands with process-group cleanup and secret redaction.
type Runner struct {
	Bin             string
	Server          string
	APIKey          string
	ConcurrentTasks int
	DryRun          bool
	WorkDir         string
	CacheDir        string
	LogOutput       io.Writer // optional additional output stream (e.g. stdout)
	ImportLogWriter io.Writer // optional writer for last-import.log
}

// BuildArgs builds the immich-go CLI argument list for targetPath.
func (r Runner) BuildArgs(targetPath string) []string {
	args := []string{
		"upload",
		"from-google-photos",
		"--server=" + r.Server,
		"--include-unmatched=true",
		"--no-ui",
		fmt.Sprintf("--concurrent-tasks=%d", r.ConcurrentTasks),
		fmt.Sprintf("--%s=%s", "api-key", r.APIKey),
	}
	if r.DryRun {
		args = append(args, "--dry-run")
	}
	args = append(args, targetPath)
	return args
}

// RedactArgs returns a copy of args with secret values replaced by REDACTED.
func RedactArgs(args []string) []string {
	out := make([]string, len(args))
	redactNext := false
	for i, a := range args {
		if redactNext {
			out[i] = "REDACTED"
			redactNext = false
			continue
		}
		if strings.HasPrefix(a, "--api-key=") {
			out[i] = "--api-key=REDACTED"
			continue
		}
		if a == "--api-key" {
			out[i] = a
			redactNext = true
			continue
		}
		out[i] = a
	}
	return out
}

// Upload runs immich-go against targetPath and returns the parsed uploaded asset count.
func (r Runner) Upload(ctx context.Context, targetPath string) (int64, error) {
	args := r.BuildArgs(targetPath)
	cmd := exec.Command(r.Bin, args...)
	cmd.Env = buildEnv(r.WorkDir, r.CacheDir)
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}

	pr, pw, err := os.Pipe()
	if err != nil {
		return 0, fmt.Errorf("create output pipe: %w", err)
	}
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return 0, fmt.Errorf("start %s (%v): %w", r.Bin, RedactArgs(args), err)
	}
	_ = pw.Close()

	done := make(chan struct{})
	go watchProcessGroupCancel(ctx, cmd, done)

	var tailBuf boundedTailBuffer
	tailBuf.limit = maxCapturedOutputPerBatch

	writers := make([]io.Writer, 0, 3)
	writers = append(writers, &tailBuf)
	if r.ImportLogWriter != nil {
		writers = append(writers, r.ImportLogWriter)
	}
	if r.LogOutput != nil {
		writers = append(writers, r.LogOutput)
	}
	var redactW *redactingWriter
	var dst io.Writer = io.MultiWriter(writers...)
	if r.APIKey != "" {
		redactW = &redactingWriter{secret: []byte(r.APIKey), dst: dst}
		dst = redactW
	}

	_, copyErr := io.Copy(dst, pr)
	if redactW != nil {
		if flushErr := redactW.Flush(); flushErr != nil && copyErr == nil {
			copyErr = flushErr
		}
	}
	_ = pr.Close()
	waitErr := cmd.Wait()
	close(done)

	imported := ParseImportedCount(tailBuf.String())

	if waitErr != nil {
		return imported, fmt.Errorf("immich-go failed (%v): %w", RedactArgs(args), waitErr)
	}
	if copyErr != nil {
		return imported, fmt.Errorf("read immich-go output: %w", copyErr)
	}
	return imported, nil
}

// ParseImportedCount extracts the imported asset count from a single immich-go invocation's output.
func ParseImportedCount(output string) int64 {
	if matches := primaryUploadedRe.FindAllStringSubmatch(output, -1); len(matches) > 0 {
		if v, err := strconv.ParseInt(matches[len(matches)-1][1], 10, 64); err == nil {
			return v
		}
	}
	if maxVal, ok := maxMatchInt64(progressUploadedRe, output); ok {
		return maxVal
	}
	if maxVal, ok := maxMatchInt64(legacyImportedRe, output); ok {
		return maxVal
	}
	return 0
}

func maxMatchInt64(re *regexp.Regexp, s string) (int64, bool) {
	matches := re.FindAllStringSubmatch(s, -1)
	if len(matches) == 0 {
		return 0, false
	}
	var maxVal int64
	found := false
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		v, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			continue
		}
		if !found || v > maxVal {
			maxVal = v
			found = true
		}
	}
	return maxVal, found
}

// PruneCacheLogs prunes immich-go_*.log files in cacheDir/immich-go,
// retaining at most MaxRetainedCacheLogs newest files and MaxRetainedCacheLogBytes total size.
func PruneCacheLogs(cacheDir string) error {
	logDir := filepath.Join(cacheDir, "immich-go")
	entries, err := os.ReadDir(logDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read immich-go cache dir %s: %w", logDir, err)
	}

	type logFile struct {
		path    string
		modTime time.Time
		size    int64
	}
	var files []logFile
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "immich-go_") || !strings.HasSuffix(name, ".log") {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		files = append(files, logFile{
			path:    filepath.Join(logDir, name),
			modTime: info.ModTime(),
			size:    info.Size(),
		})
	}

	sort.Slice(files, func(i, j int) bool {
		if !files[i].modTime.Equal(files[j].modTime) {
			return files[i].modTime.After(files[j].modTime)
		}
		return files[i].path > files[j].path
	})

	var totalSize int64
	for idx, f := range files {
		if idx >= MaxRetainedCacheLogs || (idx > 0 && totalSize+f.size > MaxRetainedCacheLogBytes) {
			if err := os.Remove(f.path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("prune cache log %s: %w", f.path, err)
			}
			continue
		}
		totalSize += f.size
	}
	return nil
}

func buildEnv(workDir, cacheDir string) []string {
	env := os.Environ()
	filtered := make([]string, 0, len(env)+2)
	for _, kv := range env {
		if strings.HasPrefix(kv, "XDG_CACHE_HOME=") || strings.HasPrefix(kv, "HOME=") {
			continue
		}
		filtered = append(filtered, kv)
	}
	if cacheDir != "" {
		filtered = append(filtered, "XDG_CACHE_HOME="+cacheDir)
	}
	if workDir != "" {
		filtered = append(filtered, "HOME="+workDir)
	}
	return filtered
}

func watchProcessGroupCancel(ctx context.Context, cmd *exec.Cmd, done <-chan struct{}) {
	select {
	case <-ctx.Done():
		if cmd.Process != nil {
			pgid := cmd.Process.Pid
			_ = unix.Kill(-pgid, unix.SIGTERM)
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				_ = unix.Kill(-pgid, unix.SIGKILL)
			}
		}
	case <-done:
	}
}

type redactingWriter struct {
	secret []byte
	dst    io.Writer
	mu     sync.Mutex
	tail   []byte
}

func (w *redactingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.secret) == 0 {
		return w.dst.Write(p)
	}
	buf := append(append([]byte(nil), w.tail...), p...)
	buf = bytes.ReplaceAll(buf, w.secret, []byte("REDACTED"))

	// Keep up to len(secret)-1 trailing bytes in case the secret spans two Write calls.
	keep := len(w.secret) - 1
	if keep > len(buf) {
		keep = len(buf)
	}
	// If buf ends with a prefix of secret, hold it back; otherwise flush everything.
	hold := 0
	for k := keep; k > 0; k-- {
		if bytes.Equal(buf[len(buf)-k:], w.secret[:k]) {
			hold = k
			break
		}
	}
	flushLen := len(buf) - hold
	if flushLen > 0 {
		if _, err := w.dst.Write(buf[:flushLen]); err != nil {
			return 0, err
		}
	}
	w.tail = append(w.tail[:0], buf[flushLen:]...)
	return len(p), nil
}

func (w *redactingWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.tail) == 0 {
		return nil
	}
	buf := bytes.ReplaceAll(w.tail, w.secret, []byte("REDACTED"))
	w.tail = w.tail[:0]
	_, err := w.dst.Write(buf)
	return err
}

type boundedTailBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *boundedTailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(p) >= b.limit {
		b.buf.Reset()
		_, _ = b.buf.Write(p[len(p)-b.limit:])
		return len(p), nil
	}
	if b.buf.Len()+len(p) > b.limit {
		drop := b.buf.Len() + len(p) - b.limit
		rem := b.buf.Bytes()[drop:]
		b.buf.Reset()
		_, _ = b.buf.Write(rem)
	}
	_, _ = b.buf.Write(p)
	return len(p), nil
}

func (b *boundedTailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
