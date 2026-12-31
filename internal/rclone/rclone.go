package rclone

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/jasonm4130-labs/gphotos-takeout-sync/internal/state"
)

// ArchiveKind identifies the supported Takeout archive extension.
type ArchiveKind string

const (
	KindTGZ ArchiveKind = "tgz"
	KindZIP ArchiveKind = "zip"
)

// Client wraps strictly read-only rclone operations against RCLONE_REMOTE.
type Client struct {
	Bin        string
	ConfigPath string
	Remote     string
}

// RemoteFile describes an archive file returned by rclone lsjson.
type RemoteFile struct {
	Path    string
	Name    string
	Size    int64
	ModTime string
	Digest  string
	BatchID string
	Kind    ArchiveKind
}

type lsjsonEntry struct {
	Path    string            `json:"Path"`
	Name    string            `json:"Name"`
	Size    int64             `json:"Size"`
	ModTime string            `json:"ModTime"`
	IsDir   bool              `json:"IsDir"`
	Hashes  map[string]string `json:"Hashes"`
}

// JoinRemote joins RCLONE_REMOTE and relPath without inserting "/" after ":" or "/".
func JoinRemote(remote, relPath string) string {
	remote = strings.TrimSpace(remote)
	relPath = strings.TrimLeft(filepath.ToSlash(relPath), "/")
	if relPath == "" {
		return remote
	}
	if strings.HasSuffix(remote, ":") || strings.HasSuffix(remote, "/") {
		return remote + relPath
	}
	return remote + "/" + relPath
}

// ArchiveKindForPath classifies a file path as tgz (.tgz/.tar.gz), zip (.zip), or unsupported.
func ArchiveKindForPath(p string) (ArchiveKind, bool) {
	lower := strings.ToLower(p)
	switch {
	case strings.HasSuffix(lower, ".tgz"), strings.HasSuffix(lower, ".tar.gz"):
		return KindTGZ, true
	case strings.HasSuffix(lower, ".zip"):
		return KindZIP, true
	default:
		return "", false
	}
}

// ListArchives lists and deterministically sorts .tgz/.tar.gz/.zip files under Remote.
// Read-only: invokes `rclone lsjson --recursive --hash --files-only`.
func (c Client) ListArchives(ctx context.Context) ([]RemoteFile, error) {
	args := []string{
		"lsjson",
		"--recursive",
		"--hash",
		"--files-only",
		"--config", c.ConfigPath,
		c.Remote,
	}
	var stdout bytes.Buffer
	var stderr limitedBuffer
	stderr.limit = 64 * 1024

	cmd := exec.Command(c.Bin, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}

	if err := runWithProcessGroup(ctx, cmd); err != nil {
		return nil, fmt.Errorf("rclone lsjson %s: %w (stderr: %s)", c.Remote, err, strings.TrimSpace(stderr.String()))
	}

	var entries []lsjsonEntry
	if err := json.Unmarshal(stdout.Bytes(), &entries); err != nil {
		return nil, fmt.Errorf("parse rclone lsjson output: %w", err)
	}

	files := make([]RemoteFile, 0, len(entries))
	for _, e := range entries {
		if e.IsDir {
			continue
		}
		rel := strings.TrimLeft(filepath.ToSlash(e.Path), "/")
		kind, ok := ArchiveKindForPath(rel)
		if !ok {
			continue
		}
		files = append(files, RemoteFile{
			Path:    rel,
			Name:    e.Name,
			Size:    e.Size,
			ModTime: e.ModTime,
			Digest:  pickDigest(e.Hashes),
			BatchID: state.DeriveBatchID(rel),
			Kind:    kind,
		})
	}

	sort.Slice(files, func(i, j int) bool {
		if files[i].BatchID != files[j].BatchID {
			return files[i].BatchID < files[j].BatchID
		}
		return files[i].Path < files[j].Path
	})
	return files, nil
}

// CatStream streams stdout from `rclone cat` and enforces exit-code validation on Close/Wait.
type CatStream struct {
	io.ReadCloser
	cmd    *exec.Cmd
	stderr *limitedBuffer
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
	waitMu sync.Mutex
	waited bool
	waitEr error
}

// OpenCat starts `rclone cat` for relPath. Callers must call Wait() (or Close()) to verify exit 0.
func (c Client) OpenCat(ctx context.Context, relPath string) (*CatStream, error) {
	target := JoinRemote(c.Remote, relPath)
	args := []string{
		"cat",
		"--config", c.ConfigPath,
		target,
	}
	subCtx, cancel := context.WithCancel(ctx)
	cmd := exec.Command(c.Bin, args...)
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return nil, fmt.Errorf("rclone cat stdout pipe: %w", err)
	}
	stderr := &limitedBuffer{limit: 64 * 1024}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("start rclone cat %s: %w", target, err)
	}

	done := make(chan struct{})
	go watchProcessGroupCancel(subCtx, cmd, done)

	return &CatStream{
		ReadCloser: stdout,
		cmd:        cmd,
		stderr:     stderr,
		cancel:     cancel,
		done:       done,
	}, nil
}

// Wait waits for `rclone cat` to exit after reading completes.
func (s *CatStream) Wait() error {
	s.waitMu.Lock()
	defer s.waitMu.Unlock()
	if s.waited {
		return s.waitEr
	}
	s.waited = true
	err := s.cmd.Wait()
	s.once.Do(func() { close(s.done) })
	s.cancel()
	if err != nil {
		s.waitEr = fmt.Errorf("rclone cat failed: %w (stderr: %s)", err, strings.TrimSpace(s.stderr.String()))
		return s.waitEr
	}
	return nil
}

// Close cancels the underlying rclone process and waits for it to exit.
func (s *CatStream) Close() error {
	s.cancel()
	_ = s.ReadCloser.Close()
	return s.Wait()
}

// CopyTo downloads a single remote file to dstPath using read-only `rclone copyto`.
func (c Client) CopyTo(ctx context.Context, relPath, dstPath string) error {
	target := JoinRemote(c.Remote, relPath)
	args := []string{
		"copyto",
		"--config", c.ConfigPath,
		target,
		dstPath,
	}
	stderr := &limitedBuffer{limit: 64 * 1024}
	cmd := exec.Command(c.Bin, args...)
	cmd.Stderr = stderr
	cmd.SysProcAttr = &unix.SysProcAttr{Setpgid: true}

	if err := runWithProcessGroup(ctx, cmd); err != nil {
		return fmt.Errorf("rclone copyto %s: %w (stderr: %s)", target, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func pickDigest(hashes map[string]string) string {
	if len(hashes) == 0 {
		return ""
	}
	for _, key := range []string{"md5", "sha256", "sha1", "MD5", "SHA256", "SHA1"} {
		if v := strings.TrimSpace(hashes[key]); v != "" {
			return v
		}
	}
	keys := make([]string, 0, len(hashes))
	for k := range hashes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if v := strings.TrimSpace(hashes[k]); v != "" {
			return v
		}
	}
	return ""
}

func runWithProcessGroup(ctx context.Context, cmd *exec.Cmd) error {
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan struct{})
	go watchProcessGroupCancel(ctx, cmd, done)
	err := cmd.Wait()
	close(done)
	return err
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

type limitedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < b.limit {
		rem := b.limit - b.buf.Len()
		if len(p) > rem {
			_, _ = b.buf.Write(p[:rem])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
