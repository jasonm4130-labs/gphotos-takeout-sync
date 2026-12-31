package sync_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jasonm4130-labs/gphotos-takeout-sync/internal/config"
	"github.com/jasonm4130-labs/gphotos-takeout-sync/internal/immichgo"
	"github.com/jasonm4130-labs/gphotos-takeout-sync/internal/rclone"
	"github.com/jasonm4130-labs/gphotos-takeout-sync/internal/state"
	syncpkg "github.com/jasonm4130-labs/gphotos-takeout-sync/internal/sync"
)

type tarItem struct {
	name string
	body []byte
}

func writeTGZFile(t *testing.T, dst string, items []tarItem) (size int64, digest string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(dst)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	mw := io.MultiWriter(f, h)
	gw := gzip.NewWriter(mw)
	tw := tar.NewWriter(gw)
	for _, it := range items {
		if err := tw.WriteHeader(&tar.Header{
			Name:     it.name,
			Mode:     0o644,
			Size:     int64(len(it.body)),
			Typeflag: tar.TypeReg,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(it.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	return st.Size(), hex.EncodeToString(h.Sum(nil))
}

func snapshotDirHashes(t *testing.T, root string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		rel, _ := filepath.Rel(root, p)
		out[filepath.ToSlash(rel)] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

type fakeEnv struct {
	root        string
	driveDir    string
	workDir     string
	stageDir    string
	logDir      string
	apiKeyFile  string
	rcloneConf  string
	rcloneBin   string
	immichGoBin string
	failOnCall  string
	secretVal   string
}

func setupFakeEnv(t *testing.T) *fakeEnv {
	t.Helper()
	root := t.TempDir()
	e := &fakeEnv{
		root:       root,
		driveDir:   filepath.Join(root, "drive"),
		workDir:    filepath.Join(root, "work"),
		stageDir:   filepath.Join(root, "stage"),
		logDir:     filepath.Join(root, "fake-logs"),
		apiKeyFile: filepath.Join(root, "secrets", "immich_api_key"),
		rcloneConf: filepath.Join(root, "secrets", "rclone_conf"),
		secretVal:  strings.Join([]string{"redaction", "check", "value", "12345"}, "-"),
	}
	for _, d := range []string{e.driveDir, e.workDir, e.stageDir, e.logDir, filepath.Dir(e.apiKeyFile)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(e.apiKeyFile, []byte(e.secretVal+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.rcloneConf, []byte("[myremote]\ntype = alias\nremote = "+e.driveDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	e.rcloneBin = filepath.Join(root, "fake-rclone")
	rcloneScript := fmt.Sprintf(`#!/bin/sh
set -eu
DRIVE_DIR=%q
LOG_DIR=%q
CMD="$1"
shift
case "$CMD" in
  lsjson)
    echo "$*" >> "$LOG_DIR/rclone_lsjson.log"
    if [ "${FAKE_RCLONE_EMPTY:-0}" = "1" ]; then
      echo "[]"
      exit 0
    fi
    python3 - "$DRIVE_DIR" <<'PY'
import hashlib, json, os, sys
root = sys.argv[1]
items = []
for dirpath, _, filenames in os.walk(root):
    for fn in sorted(filenames):
        fp = os.path.join(dirpath, fn)
        rel = os.path.relpath(fp, root).replace(os.sep, "/")
        st = os.stat(fp)
        h = hashlib.md5(open(fp, "rb").read()).hexdigest()
        items.append({
            "Path": rel,
            "Name": fn,
            "Size": st.st_size,
            "ModTime": "2026-12-01T03:00:00Z",
            "IsDir": False,
            "Hashes": {"md5": h},
        })
print(json.dumps(items))
PY
    ;;
  cat)
    # Last arg is remote:rel
    TARGET=""
    for a in "$@"; do TARGET="$a"; done
    REL="${TARGET#*:}"
    REL="${REL#Takeout/}"
    REL="${REL#/}"
    echo "$REL" >> "$LOG_DIR/rclone_cat.log"
    cat "$DRIVE_DIR/$REL"
    ;;
  copyto)
    # Last two args: src dst
    SRC=""
    DST=""
    for a in "$@"; do
      SRC="$DST"
      DST="$a"
    done
    REL="${SRC#*:}"
    REL="${REL#Takeout/}"
    REL="${REL#/}"
    echo "$REL" >> "$LOG_DIR/rclone_copyto.log"
    cp "$DRIVE_DIR/$REL" "$DST"
    ;;
  *)
    echo "unexpected rclone write/unknown cmd: $CMD" >&2
    exit 99
    ;;
esac
`, e.driveDir, e.logDir)
	if err := os.WriteFile(e.rcloneBin, []byte(rcloneScript), 0o755); err != nil {
		t.Fatal(err)
	}

	e.immichGoBin = filepath.Join(root, "fake-immich-go")
	immichScript := fmt.Sprintf(`#!/bin/sh
set -eu
LOG_DIR=%q
COUNT_FILE="$LOG_DIR/upload_call_count"
CALLS=0
if [ -f "$COUNT_FILE" ]; then
  CALLS="$(cat "$COUNT_FILE")"
fi
CALLS=$((CALLS + 1))
echo "$CALLS" > "$COUNT_FILE"

echo "ARGV:$*" >> "$LOG_DIR/immich_calls.log"
TARGET=""
for a in "$@"; do TARGET="$a"; done

if [ -n "${FAKE_SLEEP_CHILD_PID_FILE:-}" ]; then
  sleep 30 &
  echo "$!" > "$FAKE_SLEEP_CHILD_PID_FILE"
  wait
  exit 0
fi

# Record staged files visible to immich-go during this call.
if [ -d "$TARGET" ]; then
  (cd "$TARGET" && find . -type f | sort) > "$LOG_DIR/staged_call_${CALLS}.txt"
  MEDIA_COUNT="$(find "$TARGET" -type f ! -name '*.json' ! -name '.stage-batch' | wc -l | tr -d ' ')"
else
  echo "$TARGET" > "$LOG_DIR/staged_call_${CALLS}.txt"
  MEDIA_COUNT=1
fi

if [ -n "${FAKE_FAIL_ON_CALL:-}" ] && [ "$CALLS" = "$FAKE_FAIL_ON_CALL" ]; then
  echo "simulated immich-go failure on call $CALLS (token=%s)" >&2
  exit 2
fi

if [ "${FAKE_PRINT_SECRET:-0}" = "1" ]; then
  echo "debug token leak test: %s"
fi

echo "  uploaded successfully              :       ${MEDIA_COUNT}"
`, e.logDir, e.secretVal, e.secretVal)
	if err := os.WriteFile(e.immichGoBin, []byte(immichScript), 0o755); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *fakeEnv) config(flushBytes, hardCapBytes int64) config.Config {
	return config.Config{
		Source:                "drive",
		ImmichServer:          "http://127.0.0.1:2283",
		RcloneRemote:          "myremote:Takeout",
		LocalPath:             filepath.Join(e.root, "local"),
		WorkDir:               e.workDir,
		StateDir:              filepath.Join(e.workDir, "state"),
		CacheDir:              filepath.Join(e.workDir, ".cache"),
		StageDir:              e.stageDir,
		StageFlushBytes:       flushBytes,
		StageHardCapBytes:     hardCapBytes,
		ImmichConcurrentTasks: 2,
		ImmichAPIKeyFile:      e.apiKeyFile,
		RcloneConfFile:        e.rcloneConf,
		ImmichGoBin:           e.immichGoBin,
		RcloneBin:             e.rcloneBin,
	}
}

func readLines(t *testing.T, p string) []string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		t.Fatal(err)
	}
	raw := strings.TrimSpace(string(b))
	if raw == "" {
		return nil
	}
	return strings.Split(raw, "\n")
}

func readMetricsMap(t *testing.T, metricsPath string) map[string]int64 {
	t.Helper()
	out := make(map[string]int64)
	for _, line := range readLines(t, metricsPath) {
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			t.Fatalf("malformed metrics line: %q", line)
		}
		v, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil {
			t.Fatalf("non-integer metric %q: %v", line, err)
		}
		out[parts[0]] = v
	}
	return out
}

func TestRun_InterruptedResumeWithStageDirAndEmptyDirWipe(t *testing.T) {
	setupAndFail := func(t *testing.T) (*fakeEnv, map[string]string, config.Config) {
		t.Helper()
		e := setupFakeEnv(t)

		// Chunk 1: AlbumA metadata + photo + cross-chunk photo (1 flush).
		writeTGZFile(t, filepath.Join(e.driveDir, "takeout-20261201T040000Z-001.tgz"), []tarItem{
			{name: "Takeout/Google Photos/AlbumA/metadata.json", body: []byte(`{"title":"AlbumA"}`)},
			{name: "Takeout/Google Photos/AlbumA/A1.jpg", body: []byte("img-a1")},
			{name: "Takeout/Google Photos/AlbumA/A1.jpg.supplemental-metadata.json", body: []byte(`{"title":"A1.jpg"}`)},
			{name: "Takeout/Google Photos/AlbumA/CROSS.jpg", body: []byte("img-cross")},
		})
		// Chunk 2: Cross-chunk sidecar + 2 micro-batches (AlbumA -> AlbumB flush boundary).
		writeTGZFile(t, filepath.Join(e.driveDir, "takeout-20261201T040000Z-002.tgz"), []tarItem{
			{name: "Takeout/Google Photos/AlbumA/CROSS.jpg.supplemental-metadata.json", body: []byte(`{"title":"CROSS.jpg"}`)},
			{name: "Takeout/Google Photos/AlbumA/P1.jpg", body: []byte("img-p1")},
			{name: "Takeout/Google Photos/AlbumA/P1.jpg.supplemental-metadata.json", body: []byte(`{"title":"P1.jpg"}`)},
			{name: "Takeout/Google Photos/AlbumB/P2.jpg", body: []byte("img-p2")},
			{name: "Takeout/Google Photos/AlbumB/P2.jpg.supplemental-metadata.json", body: []byte(`{"title":"P2.jpg"}`)},
		})
		driveBefore := snapshotDirHashes(t, e.driveDir)

		// Seed prior last_success=1700000000 to verify preservation on failure.
		metricsPath := filepath.Join(e.workDir, "state", "metrics")
		if err := state.WriteMetrics(metricsPath, state.Metrics{
			ExitCode: 0, AssetsImported: 5, LastSuccess: 1700000000, LastRun: 1700000000,
		}); err != nil {
			t.Fatal(err)
		}

		// FlushBytes=12288:
		// Call 1 = chunk 1 complete (2 assets)
		// Call 2 = chunk 2 batch 1 (P1.jpg before AlbumB/P2.jpg; entries_committed = 3)
		// Call 3 = chunk 2 batch 2 (P2.jpg -> INJECTED FAILURE!)
		cfg := e.config(12288, 65536)
		t.Setenv("FAKE_FAIL_ON_CALL", "3")
		var logBuf bytes.Buffer
		var tick atomic.Int64
		tick.Store(1767139200)
		err := syncpkg.RunWithOptions(context.Background(), cfg, syncpkg.Options{
			LogOut: &logBuf,
			Now:    func() time.Time { return time.Unix(tick.Add(1), 0) },
		})
		if err == nil {
			t.Fatal("expected failure on injected immich-go call 3")
		}

		m := readMetricsMap(t, metricsPath)
		if m["gphotos_sync_exit_code"] != 1 || m["gphotos_sync_last_success"] != 1700000000 {
			t.Fatalf("failure metrics mismatch: %+v", m)
		}
		cp, err := state.LoadCheckpoint(filepath.Join(e.workDir, "state", "checkpoint.json"))
		if err != nil {
			t.Fatal(err)
		}
		b := cp.GetBatch("drive", "takeout-20261201T040000Z")
		if b == nil || b.Chunks["takeout-20261201T040000Z-001.tgz"].Status != "completed" {
			t.Fatalf("chunk 1 should be completed: %+v", b)
		}
		c2 := b.Chunks["takeout-20261201T040000Z-002.tgz"]
		if c2 == nil || c2.Status != "in_progress" || c2.EntriesCommitted != 3 {
			t.Fatalf("chunk 2 checkpoint mismatch: %+v (want in_progress, entries_committed=3)", c2)
		}
		return e, driveBefore, cfg
	}

	t.Run("container_restart_retains_stage_and_purges_stale_media", func(t *testing.T) {
		e, driveBefore, cfg := setupAndFail(t)
		// Drop a stale uncommitted media file in STAGE_DIR.
		staleMedia := filepath.Join(e.stageDir, "Takeout/Google Photos/AlbumB/STALE_UNCOMMITTED.jpg")
		if err := os.MkdirAll(filepath.Dir(staleMedia), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(staleMedia, []byte("stale"), 0o644); err != nil {
			t.Fatal(err)
		}

		_ = os.Remove(filepath.Join(e.logDir, "rclone_cat.log"))
		t.Setenv("FAKE_FAIL_ON_CALL", "")
		var logBuf bytes.Buffer
		err := syncpkg.RunWithOptions(context.Background(), cfg, syncpkg.Options{
			LogOut: &logBuf,
			Now:    func() time.Time { return time.Unix(1767139300, 0) },
		})
		if err != nil {
			t.Fatalf("resume failed: %v\nlog:\n%s", err, logBuf.String())
		}

		catCalls := readLines(t, filepath.Join(e.logDir, "rclone_cat.log"))
		if len(catCalls) != 1 || catCalls[0] != "takeout-20261201T040000Z-002.tgz" {
			t.Fatalf("expected only chunk 2 to be streamed on resume, got %v", catCalls)
		}

		// Call 4 (first resume upload) must NOT contain STALE_UNCOMMITTED.jpg or P1.jpg,
		// and MUST still retain AlbumA/metadata.json from chunk 1!
		staged4 := strings.Join(readLines(t, filepath.Join(e.logDir, "staged_call_4.txt")), "\n")
		if strings.Contains(staged4, "STALE_UNCOMMITTED.jpg") || strings.Contains(staged4, "P1.jpg\n") {
			t.Fatalf("resume staged stale or already-committed media:\n%s", staged4)
		}
		if !strings.Contains(staged4, "AlbumA/metadata.json") || !strings.Contains(staged4, "AlbumB/P2.jpg") {
			t.Fatalf("resume missing retained AlbumA metadata.json or P2.jpg:\n%s", staged4)
		}

		m := readMetricsMap(t, filepath.Join(e.workDir, "state", "metrics"))
		if m["gphotos_sync_exit_code"] != 0 || m["gphotos_sync_last_success"] != 1767139300 {
			t.Fatalf("resume success metrics mismatch: %+v", m)
		}
		driveAfter := snapshotDirHashes(t, e.driveDir)
		if fmt.Sprint(driveBefore) != fmt.Sprint(driveAfter) {
			t.Fatal("drive contents were modified")
		}
	})

	t.Run("pod_restart_emptydir_wipe_restores_sidecar_bundle", func(t *testing.T) {
		e, driveBefore, cfg := setupAndFail(t)
		// Wipe STAGE_DIR completely (simulating Pod eviction / emptyDir loss).
		if err := state.ClearDirContents(e.stageDir); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(e.logDir, "rclone_cat.log"))
		t.Setenv("FAKE_FAIL_ON_CALL", "")
		var logBuf bytes.Buffer
		err := syncpkg.RunWithOptions(context.Background(), cfg, syncpkg.Options{
			LogOut: &logBuf,
			Now:    func() time.Time { return time.Unix(1767139400, 0) },
		})
		if err != nil {
			t.Fatalf("pod-restart resume failed: %v\nlog:\n%s", err, logBuf.String())
		}

		catCalls := readLines(t, filepath.Join(e.logDir, "rclone_cat.log"))
		if len(catCalls) != 1 || catCalls[0] != "takeout-20261201T040000Z-002.tgz" {
			t.Fatalf("expected only chunk 2 to be streamed on pod-restart resume, got %v", catCalls)
		}

		staged4 := strings.Join(readLines(t, filepath.Join(e.logDir, "staged_call_4.txt")), "\n")
		// Restored from batch-sidecars.tar.gz (chunk 1) + fast-forward (chunk 2 entries 1..3):
		if !strings.Contains(staged4, "AlbumA/metadata.json") || !strings.Contains(staged4, "CROSS.jpg.supplemental-metadata.json") {
			t.Fatalf("expected restored chunk 1 + fast-forward chunk 2 sidecars:\n%s", staged4)
		}
		if strings.Contains(staged4, "P1.jpg\n") {
			t.Fatalf("committed media P1.jpg must not be re-staged on fast-forward:\n%s", staged4)
		}
		if !strings.Contains(staged4, "AlbumB/P2.jpg") {
			t.Fatalf("remaining media P2.jpg missing:\n%s", staged4)
		}
		// Sidecar bundle and stage dir must be cleaned up after batch completion.
		if _, err := os.Stat(filepath.Join(e.workDir, "state", "batch-sidecars.tar.gz")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected batch-sidecars.tar.gz to be removed after batch completion, err=%v", err)
		}
		driveAfter := snapshotDirHashes(t, e.driveDir)
		if fmt.Sprint(driveBefore) != fmt.Sprint(driveAfter) {
			t.Fatal("drive contents were modified")
		}
	})
}

func TestRun_RepeatRunSkipNewBatchAndDryRun(t *testing.T) {
	e := setupFakeEnv(t)
	writeTGZFile(t, filepath.Join(e.driveDir, "takeout-20261201T040000Z-001.tgz"), []tarItem{
		{name: "Takeout/Google Photos/Photos/1.jpg", body: []byte("img1")},
	})
	cfg := e.config(1<<20, 2<<20)

	// 1. DRY_RUN=1: runs immich-go with --dry-run, preserves last_success=0, does not mark completed.
	cfgDry := cfg
	cfgDry.DryRun = true
	if err := syncpkg.RunWithOptions(context.Background(), cfgDry, syncpkg.Options{
		LogOut: io.Discard,
		Now:    func() time.Time { return time.Unix(1767139000, 0) },
	}); err != nil {
		t.Fatalf("dry-run failed: %v", err)
	}
	calls := readLines(t, filepath.Join(e.logDir, "immich_calls.log"))
	if len(calls) != 1 || !strings.Contains(calls[0], "--dry-run") {
		t.Fatalf("expected --dry-run in immich-go args, got %v", calls)
	}
	mDry := readMetricsMap(t, filepath.Join(e.workDir, "state", "metrics"))
	if mDry["gphotos_sync_exit_code"] != 0 || mDry["gphotos_sync_last_success"] != 0 {
		t.Fatalf("dry-run metrics mismatch: %+v", mDry)
	}

	// 2. Real run: imports batch 1 and updates last_success=1767139100.
	if err := syncpkg.RunWithOptions(context.Background(), cfg, syncpkg.Options{
		LogOut: io.Discard,
		Now:    func() time.Time { return time.Unix(1767139100, 0) },
	}); err != nil {
		t.Fatalf("real run failed: %v", err)
	}
	m1 := readMetricsMap(t, filepath.Join(e.workDir, "state", "metrics"))
	if m1["gphotos_sync_exit_code"] != 0 || m1["gphotos_sync_assets_imported"] != 1 || m1["gphotos_sync_last_success"] != 1767139100 {
		t.Fatalf("real run metrics mismatch: %+v", m1)
	}

	// 3. Repeat run with same Drive: skips completely, assets_imported=0, preserves last_success=1767139100.
	_ = os.Remove(filepath.Join(e.logDir, "rclone_cat.log"))
	if err := syncpkg.RunWithOptions(context.Background(), cfg, syncpkg.Options{
		LogOut: io.Discard,
		Now:    func() time.Time { return time.Unix(1767139200, 0) },
	}); err != nil {
		t.Fatalf("repeat run failed: %v", err)
	}
	if got := readLines(t, filepath.Join(e.logDir, "rclone_cat.log")); len(got) != 0 {
		t.Fatalf("repeat run must not call rclone cat, got %v", got)
	}
	m2 := readMetricsMap(t, filepath.Join(e.workDir, "state", "metrics"))
	if m2["gphotos_sync_exit_code"] != 0 || m2["gphotos_sync_assets_imported"] != 0 || m2["gphotos_sync_last_success"] != 1767139100 || m2["gphotos_sync_last_run"] != 1767139200 {
		t.Fatalf("repeat run metrics mismatch: %+v", m2)
	}

	// 4. Add a new batch alongside old completed batch: only new batch is downloaded/imported.
	writeTGZFile(t, filepath.Join(e.driveDir, "takeout-20261215T040000Z-001.tgz"), []tarItem{
		{name: "Takeout/Google Photos/Photos/2.jpg", body: []byte("img2")},
	})
	if err := syncpkg.RunWithOptions(context.Background(), cfg, syncpkg.Options{
		LogOut: io.Discard,
		Now:    func() time.Time { return time.Unix(1767139500, 0) },
	}); err != nil {
		t.Fatalf("new batch run failed: %v", err)
	}
	catNew := readLines(t, filepath.Join(e.logDir, "rclone_cat.log"))
	if len(catNew) != 1 || catNew[0] != "takeout-20261215T040000Z-001.tgz" {
		t.Fatalf("expected only new batch to stream, got %v", catNew)
	}
	m3 := readMetricsMap(t, filepath.Join(e.workDir, "state", "metrics"))
	if m3["gphotos_sync_assets_imported"] != 1 || m3["gphotos_sync_last_success"] != 1767139500 {
		t.Fatalf("new batch metrics mismatch: %+v", m3)
	}
}

func TestRun_EmptyDriveFailsLoud(t *testing.T) {
	e := setupFakeEnv(t)
	metricsPath := filepath.Join(e.workDir, "state", "metrics")
	_ = state.WriteMetrics(metricsPath, state.Metrics{ExitCode: 0, AssetsImported: 2, LastSuccess: 1700000123, LastRun: 1700000123})
	t.Setenv("FAKE_RCLONE_EMPTY", "1")

	err := syncpkg.RunWithOptions(context.Background(), e.config(1<<20, 2<<20), syncpkg.Options{
		LogOut: io.Discard,
		Now:    func() time.Time { return time.Unix(1767139600, 0) },
	})
	if err == nil {
		t.Fatal("expected empty drive to fail loud")
	}
	m := readMetricsMap(t, metricsPath)
	if m["gphotos_sync_exit_code"] != 1 || m["gphotos_sync_assets_imported"] != 0 || m["gphotos_sync_last_success"] != 1700000123 {
		t.Fatalf("empty drive metrics mismatch: %+v", m)
	}
}

func TestRun_LocalModeTGZAndExtractedDir(t *testing.T) {
	e := setupFakeEnv(t)
	localTGZDir := filepath.Join(e.root, "local-tgz")
	writeTGZFile(t, filepath.Join(localTGZDir, "takeout-20261201T040000Z-001.tgz"), []tarItem{
		{name: "Takeout/Photos/L1.jpg", body: []byte("local1")},
	})
	before := snapshotDirHashes(t, localTGZDir)

	cfg := e.config(1<<20, 2<<20)
	cfg.Source = "local"
	cfg.LocalPath = localTGZDir
	if err := syncpkg.RunWithOptions(context.Background(), cfg, syncpkg.Options{
		LogOut: io.Discard,
		Now:    func() time.Time { return time.Unix(1767139700, 0) },
	}); err != nil {
		t.Fatalf("local tgz failed: %v", err)
	}
	if fmt.Sprint(before) != fmt.Sprint(snapshotDirHashes(t, localTGZDir)) {
		t.Fatal("local .tgz source was modified")
	}
	cp, err := state.LoadCheckpoint(filepath.Join(e.workDir, "state", "checkpoint.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cp.GetBatch("local", "takeout-20261201T040000Z") == nil {
		t.Fatal("expected local checkpoint namespace")
	}

	// Extracted directory (no .tgz) bypasses checkpointing and invokes immich-go directly.
	extractedDir := filepath.Join(e.root, "local-extracted")
	if err := os.MkdirAll(extractedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extractedDir, "P.jpg"), []byte("raw"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.LocalPath = extractedDir
	if err := syncpkg.RunWithOptions(context.Background(), cfg, syncpkg.Options{
		LogOut: io.Discard,
		Now:    func() time.Time { return time.Unix(1767139800, 0) },
	}); err != nil {
		t.Fatalf("local extracted failed: %v", err)
	}
	m := readMetricsMap(t, filepath.Join(e.workDir, "state", "metrics"))
	if m["gphotos_sync_exit_code"] != 0 || m["gphotos_sync_last_success"] != 1767139800 {
		t.Fatalf("local extracted metrics mismatch: %+v", m)
	}
}

func TestRun_SignalCancelKillsProcessGroupAndWritesExit1(t *testing.T) {
	e := setupFakeEnv(t)
	writeTGZFile(t, filepath.Join(e.driveDir, "takeout-20261201T040000Z-001.tgz"), []tarItem{
		{name: "Takeout/Photos/1.jpg", body: []byte("img1")},
	})
	metricsPath := filepath.Join(e.workDir, "state", "metrics")
	_ = state.WriteMetrics(metricsPath, state.Metrics{ExitCode: 0, AssetsImported: 3, LastSuccess: 1700000555, LastRun: 1700000555})

	pidFile := filepath.Join(e.root, "child.pid")
	t.Setenv("FAKE_SLEEP_CHILD_PID_FILE", pidFile)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for range 100 {
			if _, err := os.Stat(pidFile); err == nil {
				cancel()
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		cancel()
	}()

	err := syncpkg.RunWithOptions(ctx, e.config(1<<20, 2<<20), syncpkg.Options{
		LogOut: io.Discard,
		Now:    func() time.Time { return time.Unix(1767139900, 0) },
	})
	if err == nil {
		t.Fatal("expected error after signal cancellation")
	}

	m := readMetricsMap(t, metricsPath)
	if m["gphotos_sync_exit_code"] != 1 || m["gphotos_sync_last_success"] != 1700000555 {
		t.Fatalf("signal cancel metrics mismatch: %+v", m)
	}
	if pidBytes, err := os.ReadFile(pidFile); err == nil {
		if pid, convErr := strconv.Atoi(strings.TrimSpace(string(pidBytes))); convErr == nil {
			time.Sleep(50 * time.Millisecond)
			if killErr := syscall.Kill(pid, 0); killErr == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				t.Fatalf("child process %d survived process-group cancellation", pid)
			}
		}
	}
}

func TestRun_LockContentionAndSecretRedaction(t *testing.T) {
	e := setupFakeEnv(t)
	writeTGZFile(t, filepath.Join(e.driveDir, "takeout-20261201T040000Z-001.tgz"), []tarItem{
		{name: "Takeout/Photos/1.jpg", body: []byte("img1")},
	})
	cfg := e.config(1<<20, 2<<20)

	// 1. Lock contention emits exit_code=1 and does NOT prune cache logs while lock is held.
	logSub := filepath.Join(cfg.CacheDir, "immich-go")
	if err := os.MkdirAll(logSub, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range immichgo.MaxRetainedCacheLogs + 5 {
		p := filepath.Join(logSub, fmt.Sprintf("immich-go_2026-12-%02d.log", i+1))
		if err := os.WriteFile(p, []byte("log"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	lock, err := state.AcquireLock(filepath.Join(cfg.StateDir, "sync.lock"))
	if err != nil {
		t.Fatal(err)
	}
	err = syncpkg.RunWithOptions(context.Background(), cfg, syncpkg.Options{LogOut: io.Discard})
	_ = lock.Release()
	if err == nil || !strings.Contains(err.Error(), "already active") {
		t.Fatalf("expected lock contention error, got %v", err)
	}
	mLock := readMetricsMap(t, filepath.Join(cfg.StateDir, "metrics"))
	if mLock["gphotos_sync_exit_code"] != 1 {
		t.Fatalf("expected exit_code=1 on lock contention, got %+v", mLock)
	}
	if entries, err := os.ReadDir(logSub); err != nil || len(entries) != immichgo.MaxRetainedCacheLogs+5 {
		t.Fatalf("expected PruneCacheLogs to be skipped on lock failure (keep %d), got %d (err=%v)", immichgo.MaxRetainedCacheLogs+5, len(entries), err)
	}

	// 2. Secret redaction across stdout, last-import.log, metrics, checkpoint, and error output.
	t.Setenv("FAKE_PRINT_SECRET", "1")
	t.Setenv("FAKE_FAIL_ON_CALL", "1")
	var outBuf bytes.Buffer
	err = syncpkg.RunWithOptions(context.Background(), cfg, syncpkg.Options{LogOut: &outBuf})
	if err == nil {
		t.Fatal("expected failure on call 1")
	}
	if strings.Contains(err.Error(), e.secretVal) {
		t.Fatalf("secret leaked in returned error: %v", err)
	}
	if strings.Contains(outBuf.String(), e.secretVal) {
		t.Fatalf("secret leaked in stdout log:\n%s", outBuf.String())
	}
	for _, fname := range []string{"last-import.log", "metrics", "checkpoint.json"} {
		b, _ := os.ReadFile(filepath.Join(cfg.StateDir, fname))
		if strings.Contains(string(b), e.secretVal) {
			t.Fatalf("secret leaked in %s:\n%s", fname, string(b))
		}
	}
}

func TestHelpers_ParseCountPruneLogsAndJoinRemote(t *testing.T) {
	// ParseImportedCount
	v032Out := `
Asset Lifecycle (PROCESSED):
  uploaded successfully              :       42  (123 MB)
`
	if got := immichgo.ParseImportedCount(v032Out); got != 42 {
		t.Fatalf("ParseImportedCount(v0.32.0) = %d, want 42", got)
	}
	if got := immichgo.ParseImportedCount("Immich read 100%, Uploaded 17  "); got != 17 {
		t.Fatalf("ParseImportedCount(progress) = %d, want 17", got)
	}
	if got := immichgo.ParseImportedCount("9 imported"); got != 9 {
		t.Fatalf("ParseImportedCount(legacy) = %d, want 9", got)
	}

	// PruneCacheLogs keeps <= MaxRetainedCacheLogs newest files.
	cacheDir := t.TempDir()
	logSub := filepath.Join(cacheDir, "immich-go")
	if err := os.MkdirAll(logSub, 0o755); err != nil {
		t.Fatal(err)
	}
	baseTime := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := range 14 {
		p := filepath.Join(logSub, fmt.Sprintf("immich-go_2026-12-%02d.log", i+1))
		if err := os.WriteFile(p, []byte("log"), 0o644); err != nil {
			t.Fatal(err)
		}
		ts := baseTime.Add(time.Duration(i) * time.Hour)
		_ = os.Chtimes(p, ts, ts)
	}
	if err := immichgo.PruneCacheLogs(cacheDir); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(logSub)
	if len(entries) != immichgo.MaxRetainedCacheLogs {
		t.Fatalf("PruneCacheLogs retained %d files, want %d", len(entries), immichgo.MaxRetainedCacheLogs)
	}

	// JoinRemote
	joinCases := []struct {
		remote, rel, want string
	}{
		{"myremote:", "Takeout/a.tgz", "myremote:Takeout/a.tgz"},
		{"myremote:Takeout", "a.tgz", "myremote:Takeout/a.tgz"},
		{"myremote:Takeout/", "/a.tgz", "myremote:Takeout/a.tgz"},
	}
	for _, tc := range joinCases {
		if got := rclone.JoinRemote(tc.remote, tc.rel); got != tc.want {
			t.Errorf("JoinRemote(%q, %q) = %q, want %q", tc.remote, tc.rel, got, tc.want)
		}
	}
}
