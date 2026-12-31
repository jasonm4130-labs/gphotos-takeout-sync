package state_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jasonm4130-labs/gphotos-takeout-sync/internal/state"
)

func TestDeriveBatchID(t *testing.T) {
	cases := []struct {
		rel  string
		want string
	}{
		{"takeout-20261201T040000Z-001.tgz", "takeout-20261201T040000Z"},
		{"Takeout/takeout-20261201t040000z-2-001.tar.gz", "takeout-20261201T040000Z"},
		{"Takeout/takeout-20261201T040000Z-003.zip", "takeout-20261201T040000Z"},
		{"album/custom.tgz", "album"},
		{"custom.tgz", "default"},
	}
	for _, tc := range cases {
		if got := state.DeriveBatchID(tc.rel); got != tc.want {
			t.Errorf("DeriveBatchID(%q) = %q, want %q", tc.rel, got, tc.want)
		}
	}
}

func TestCheckpointLoadSaveAndIdentity(t *testing.T) {
	dir := t.TempDir()
	cpPath := filepath.Join(dir, "checkpoint.json")

	cp, err := state.LoadCheckpoint(cpPath)
	if err != nil {
		t.Fatalf("LoadCheckpoint missing: %v", err)
	}
	if cp.Version != state.CheckpointVersion {
		t.Fatalf("version = %d, want %d", cp.Version, state.CheckpointVersion)
	}

	b := cp.EnsureBatch("drive", "takeout-20261201T040000Z", "2026-12-31T04:00:00Z")
	b.Chunks["c1.tgz"] = &state.ChunkState{
		Path:             "c1.tgz",
		Size:             1024,
		ModTime:          "2026-12-01T03:00:00Z",
		Digest:           "abc123",
		Status:           "completed",
		EntriesCommitted: 42,
		AssetsImported:   21,
	}
	if err := state.SaveCheckpoint(cpPath, cp); err != nil {
		t.Fatalf("SaveCheckpoint: %v", err)
	}

	loaded, err := state.LoadCheckpoint(cpPath)
	if err != nil {
		t.Fatalf("LoadCheckpoint existing: %v", err)
	}
	gotBatch := loaded.GetBatch("drive", "takeout-20261201T040000Z")
	if gotBatch == nil || gotBatch.Chunks["c1.tgz"].EntriesCommitted != 42 {
		t.Fatalf("roundtrip mismatch: %+v", gotBatch)
	}
	if loaded.GetBatch("local", "takeout-20261201T040000Z") != nil {
		t.Fatal("drive and local namespaces must be isolated")
	}

	cs := gotBatch.Chunks["c1.tgz"]
	idCases := []struct {
		name    string
		size    int64
		modTime string
		digest  string
		want    bool
	}{
		{"exact_match", 1024, "2026-12-01T03:00:00Z", "abc123", true},
		{"digest_match_diff_mtime", 1024, "2026-12-02T03:00:00Z", "abc123", true},
		{"digest_mismatch", 1024, "2026-12-01T03:00:00Z", "zzz999", false},
		{"size_mismatch", 2048, "2026-12-01T03:00:00Z", "abc123", false},
		{"no_digest_mtime_match", 1024, "2026-12-01T03:00:00Z", "", true},
		{"no_digest_mtime_mismatch", 1024, "2026-12-02T03:00:00Z", "", false},
	}
	for _, tc := range idCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := state.IsChunkCompleted(cs, tc.size, tc.modTime, tc.digest); got != tc.want {
				t.Errorf("IsChunkCompleted = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSidecarBundleAndPrepareStageDir(t *testing.T) {
	dir := t.TempDir()
	stageDir := filepath.Join(dir, "stage")
	bundlePath := filepath.Join(dir, "state", "batch-sidecars.tar.gz")
	batchID := "takeout-20261201T040000Z"

	if err := state.PrepareStageDir(stageDir, bundlePath, batchID, false); err != nil {
		t.Fatalf("initial PrepareStageDir: %v", err)
	}
	jsonPath := filepath.Join(stageDir, "Takeout", "Album", "metadata.json")
	mediaPath := filepath.Join(stageDir, "Takeout", "Album", "stale.jpg")
	if err := os.MkdirAll(filepath.Dir(jsonPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jsonPath, []byte(`{"title":"Album"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mediaPath, []byte("stale-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Container restart with STAGE_DIR intact: purges stale media, keeps JSON.
	if err := state.PrepareStageDir(stageDir, bundlePath, batchID, true); err != nil {
		t.Fatalf("restart PrepareStageDir: %v", err)
	}
	if _, err := os.Stat(mediaPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale media to be purged, err=%v", err)
	}
	if _, err := os.Stat(jsonPath); err != nil {
		t.Fatalf("expected JSON sidecar to remain: %v", err)
	}

	// Save bundle, wipe STAGE_DIR (Pod restart emptyDir wipe), restore bundle.
	if err := state.SaveSidecarBundle(stageDir, bundlePath, batchID); err != nil {
		t.Fatalf("SaveSidecarBundle: %v", err)
	}
	if err := state.ClearDirContents(stageDir); err != nil {
		t.Fatalf("ClearDirContents: %v", err)
	}
	if err := state.PrepareStageDir(stageDir, bundlePath, batchID, true); err != nil {
		t.Fatalf("emptyDir restore PrepareStageDir: %v", err)
	}
	restored, err := os.ReadFile(jsonPath)
	if err != nil || string(restored) != `{"title":"Album"}` {
		t.Fatalf("restored sidecar mismatch: data=%q err=%v", string(restored), err)
	}

	// Switching to a different batch must NOT restore the previous batch's sidecars.
	if err := state.PrepareStageDir(stageDir, bundlePath, "takeout-20261215T040000Z", true); err != nil {
		t.Fatalf("other batch PrepareStageDir: %v", err)
	}
	if _, err := os.Stat(jsonPath); !os.IsNotExist(err) {
		t.Fatalf("expected previous batch sidecar to be absent, err=%v", err)
	}
}

func TestMetricsAndLock(t *testing.T) {
	dir := t.TempDir()
	metricsPath := filepath.Join(dir, "metrics")
	if got := state.ReadPriorLastSuccess(metricsPath); got != 0 {
		t.Fatalf("missing metrics last_success = %d, want 0", got)
	}
	if err := state.WriteMetrics(metricsPath, state.Metrics{
		ExitCode:       0,
		AssetsImported: 123,
		LastSuccess:    1767139200,
		LastRun:        1767139250,
	}); err != nil {
		t.Fatalf("WriteMetrics: %v", err)
	}
	if got := state.ReadPriorLastSuccess(metricsPath); got != 1767139200 {
		t.Fatalf("ReadPriorLastSuccess = %d, want 1767139200", got)
	}
	raw, _ := os.ReadFile(metricsPath)
	want := "gphotos_sync_exit_code=0\ngphotos_sync_assets_imported=123\ngphotos_sync_last_success=1767139200\ngphotos_sync_last_run=1767139250\n"
	if string(raw) != want {
		t.Fatalf("metrics content mismatch:\ngot:\n%s\nwant:\n%s", string(raw), want)
	}

	lockPath := filepath.Join(dir, "sync.lock")
	l1, err := state.AcquireLock(lockPath)
	if err != nil {
		t.Fatalf("AcquireLock 1: %v", err)
	}
	if _, err := state.AcquireLock(lockPath); err == nil || !strings.Contains(err.Error(), "already active") {
		t.Fatalf("expected lock contention error, got %v", err)
	}
	if err := l1.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	l2, err := state.AcquireLock(lockPath)
	if err != nil {
		t.Fatalf("AcquireLock after release: %v", err)
	}
	_ = l2.Release()
}
