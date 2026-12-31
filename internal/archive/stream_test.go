package archive_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jasonm4130-labs/gphotos-takeout-sync/internal/archive"
)

type tarSpec struct {
	name     string
	typeflag byte
	mode     int64
	body     []byte
	linkname string
}

func buildTGZ(t *testing.T, specs []tarSpec) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, s := range specs {
		tf := s.typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		mode := s.mode
		if mode == 0 {
			if tf == tar.TypeDir {
				mode = 0o755
			} else {
				mode = 0o644
			}
		}
		hdr := &tar.Header{
			Name:     s.name,
			Mode:     mode,
			Size:     int64(len(s.body)),
			Typeflag: tf,
			Linkname: s.linkname,
		}
		if tf == tar.TypeDir {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header %s: %v", s.name, err)
		}
		if tf == tar.TypeReg && len(s.body) > 0 {
			if _, err := tw.Write(s.body); err != nil {
				t.Fatalf("write tar body %s: %v", s.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

func TestBlockBytes(t *testing.T) {
	cases := []struct {
		size int64
		want int64
	}{
		{0, 4096},
		{-1, 4096},
		{1, 4096},
		{4096, 4096},
		{4097, 8192},
		{8192, 8192},
	}
	for _, tc := range cases {
		if got := archive.BlockBytes(tc.size); got != tc.want {
			t.Errorf("BlockBytes(%d) = %d, want %d", tc.size, got, tc.want)
		}
	}
}

func TestStreamExtractTGZ_TarSafety(t *testing.T) {
	cases := []struct {
		name string
		spec tarSpec
	}{
		{name: "symlink", spec: tarSpec{name: "Takeout/badlink", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"}},
		{name: "hardlink", spec: tarSpec{name: "Takeout/badhard", typeflag: tar.TypeLink, linkname: "Takeout/other"}},
		{name: "char_dev", spec: tarSpec{name: "Takeout/badchar", typeflag: tar.TypeChar}},
		{name: "block_dev", spec: tarSpec{name: "Takeout/badblk", typeflag: tar.TypeBlock}},
		{name: "fifo", spec: tarSpec{name: "Takeout/badfifo", typeflag: tar.TypeFifo}},
		{name: "absolute_path", spec: tarSpec{name: "/etc/passwd", typeflag: tar.TypeReg, body: []byte("x")}},
		{name: "traversal", spec: tarSpec{name: "Takeout/../../escape.jpg", typeflag: tar.TypeReg, body: []byte("x")}},
		{name: "reserved_marker", spec: tarSpec{name: ".stage-batch", typeflag: tar.TypeReg, body: []byte("x")}},
		{name: "dot_regular_file", spec: tarSpec{name: ".", typeflag: tar.TypeReg, body: []byte("x")}},
		{name: "dot_slash_regular_file", spec: tarSpec{name: "./.", typeflag: tar.TypeReg, body: []byte("x")}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stageDir := t.TempDir()
			raw := buildTGZ(t, []tarSpec{tc.spec})
			_, err := archive.StreamExtractTGZ(context.Background(), bytes.NewReader(raw), archive.StreamConfig{
				StageDir:     stageDir,
				FlushBytes:   1 << 20,
				HardCapBytes: 2 << 20,
			})
			if err == nil {
				t.Fatalf("expected error for unsafe entry %s, got nil", tc.name)
			}
		})
	}
}

func TestStreamExtractTGZ_ReadOnlyModeNormalization(t *testing.T) {
	stageDir := t.TempDir()
	existing := filepath.Join(stageDir, "Takeout", "Album", "IMG_0001.jpg")
	if err := os.MkdirAll(filepath.Dir(existing), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(existing, []byte("old"), 0o444); err != nil {
		t.Fatal(err)
	}

	raw := buildTGZ(t, []tarSpec{
		{name: "Takeout/Album/", typeflag: tar.TypeDir, mode: 0o555},
		{name: "Takeout/Album/IMG_0001.jpg", mode: 0o444, body: []byte("new-jpeg")},
		{name: "Takeout/Album/IMG_0001.jpg.supplemental-metadata.json", mode: 0o444, body: []byte(`{"title":"IMG_0001.jpg"}`)},
	})

	uploads := 0
	res, err := archive.StreamExtractTGZ(context.Background(), bytes.NewReader(raw), archive.StreamConfig{
		StageDir:     stageDir,
		FlushBytes:   1 << 20,
		HardCapBytes: 2 << 20,
		OnUpload: func(ctx context.Context) error {
			uploads++
			data, err := os.ReadFile(existing)
			if err != nil {
				return err
			}
			if string(data) != "new-jpeg" {
				t.Fatalf("expected overwritten content 'new-jpeg', got %q", string(data))
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("StreamExtractTGZ failed: %v", err)
	}
	if uploads != 1 || res.MediaStaged != 1 || res.JSONRetained != 1 {
		t.Fatalf("unexpected result: uploads=%d res=%+v", uploads, res)
	}
	if _, err := os.Stat(existing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected flushed media to be deleted, stat err=%v", err)
	}
	if _, err := os.Stat(existing + ".supplemental-metadata.json"); err != nil {
		t.Fatalf("expected json sidecar to be retained: %v", err)
	}
}

func TestStreamExtractTGZ_GzipCorruptionAndUpstreamFailure(t *testing.T) {
	full := buildTGZ(t, []tarSpec{
		{name: "Takeout/Photos/IMG_1.jpg", body: bytes.Repeat([]byte("a"), 2048)},
		{name: "Takeout/Photos/IMG_1.jpg.supplemental-metadata.json", body: []byte(`{"title":"IMG_1.jpg"}`)},
	})

	t.Run("truncated_gzip_trailer", func(t *testing.T) {
		stageDir := t.TempDir()
		commits := 0
		_, err := archive.StreamExtractTGZ(context.Background(), bytes.NewReader(full[:len(full)-6]), archive.StreamConfig{
			StageDir:     stageDir,
			FlushBytes:   1 << 20,
			HardCapBytes: 2 << 20,
			OnCommit:     func(int64) error { commits++; return nil },
		})
		if err == nil {
			t.Fatal("expected error on truncated gzip stream")
		}
		if commits != 0 {
			t.Fatalf("expected 0 commits on truncated stream, got %d", commits)
		}
	})

	t.Run("corrupted_gzip_bytes", func(t *testing.T) {
		corrupt := append([]byte(nil), full...)
		corrupt[len(corrupt)-1] ^= 0xff
		corrupt[len(corrupt)-2] ^= 0xff
		_, err := archive.StreamExtractTGZ(context.Background(), bytes.NewReader(corrupt), archive.StreamConfig{
			StageDir:     t.TempDir(),
			FlushBytes:   1 << 20,
			HardCapBytes: 2 << 20,
		})
		if err == nil {
			t.Fatal("expected error on corrupted gzip trailer")
		}
	})

	t.Run("upstream_error", func(t *testing.T) {
		commits := 0
		_, err := archive.StreamExtractTGZ(context.Background(), bytes.NewReader(full), archive.StreamConfig{
			StageDir:     t.TempDir(),
			FlushBytes:   1 << 20,
			HardCapBytes: 2 << 20,
			ValidateUpstream: func() error {
				return errors.New("rclone cat exit status 1")
			},
			OnCommit: func(int64) error { commits++; return nil },
		})
		if err == nil || !strings.Contains(err.Error(), "rclone cat") {
			t.Fatalf("expected upstream error, got %v", err)
		}
		if commits != 0 {
			t.Fatalf("expected 0 commits when upstream fails, got %d", commits)
		}
	})
}

func TestStreamExtractTGZ_BlockRoundedFlushAndSidecarRetention(t *testing.T) {
	// Each file rounds up to at least 4096 bytes.
	// FlushBytes = 12288 (3 blocks), HardCapBytes = 24576 (6 blocks).
	// Entry 1: AlbumA/1.jpg (4096) -> staged=4096
	// Entry 2: AlbumA/1.jpg.json (4096) -> staged=8192 (sidecar NEVER triggers pre-entry flush)
	// Entry 3: AlbumA/2.jpg (4096) -> staged=8192 < FlushBytes; +4096 <= HardCap -> staged=12288
	// Entry 4: AlbumA/2.jpg.json (4096) -> staged=16384 (sidecar never triggers flush; kept with 2.jpg!)
	// Entry 5: AlbumB/3.jpg (4096) -> staged=16384 >= FlushBytes AND curDir != lastDir -> FLUSH batch 1 (commits entry 4)!
	//          After flush: retainedJSON=8192, staged=8192+4096=12288
	// Entry 6: AlbumB/4.jpg (12288) -> staged=12288 + 12288 = 24576 <= HardCap (does not flush)
	// Entry 7: AlbumB/5.jpg (4096) -> staged=24576 + 4096 > 24576 -> HardCap FLUSH batch 2 (commits entry 6)!
	stageDir := t.TempDir()
	raw := buildTGZ(t, []tarSpec{
		{name: "Takeout/AlbumA/1.jpg", body: []byte("m1")},
		{name: "Takeout/AlbumA/1.jpg.supplemental-metadata.json", body: []byte(`{"title":"1.jpg"}`)},
		{name: "Takeout/AlbumA/2.jpg", body: []byte("m2")},
		{name: "Takeout/AlbumA/2.jpg.supplemental-metadata.json", body: []byte(`{"title":"2.jpg"}`)},
		{name: "Takeout/AlbumB/3.jpg", body: []byte("m3")},
		{name: "Takeout/AlbumB/4.jpg", body: bytes.Repeat([]byte("4"), 12288)},
		{name: "Takeout/AlbumB/5.jpg", body: []byte("m5")},
	})

	var batches [][]string
	var commits []int64
	res, err := archive.StreamExtractTGZ(context.Background(), bytes.NewReader(raw), archive.StreamConfig{
		StageDir:     stageDir,
		FlushBytes:   12288,
		HardCapBytes: 24576,
		OnUpload: func(ctx context.Context) error {
			var staged []string
			err := filepath.WalkDir(stageDir, func(p string, d os.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				rel, _ := filepath.Rel(stageDir, p)
				staged = append(staged, filepath.ToSlash(rel))
				return nil
			})
			if err != nil {
				return err
			}
			batches = append(batches, staged)
			return nil
		},
		OnCommit: func(idx int64) error {
			commits = append(commits, idx)
			return nil
		},
	})
	if err != nil {
		t.Fatalf("StreamExtractTGZ failed: %v", err)
	}
	if res.Flushes != 3 || len(batches) != 3 {
		t.Fatalf("expected 3 flushes, got res=%+v batches=%v", res, batches)
	}
	wantCommits := []int64{4, 6, 7}
	for i, w := range wantCommits {
		if commits[i] != w {
			t.Fatalf("commits = %v, want %v", commits, wantCommits)
		}
	}
	// Batch 2 must still see retained AlbumA sidecars alongside AlbumB/3.jpg and 4.jpg.
	b2 := strings.Join(batches[1], ",")
	if !strings.Contains(b2, "Takeout/AlbumA/2.jpg.supplemental-metadata.json") || !strings.Contains(b2, "Takeout/AlbumB/4.jpg") {
		t.Fatalf("batch 2 missing retained sidecar or staged media: %v", batches[1])
	}
}

func TestStreamExtractTGZ_SingleEntryExceedsHardCap(t *testing.T) {
	stageDir := t.TempDir()
	raw := buildTGZ(t, []tarSpec{
		{name: "Takeout/AlbumA/meta.json", body: []byte(`{"title":"A"}`)},     // 4096 blocks retained
		{name: "Takeout/AlbumA/huge.jpg", body: bytes.Repeat([]byte("x"), 9000)}, // 12288 blocks -> 4096+12288 = 16384 > 12288
	})
	_, err := archive.StreamExtractTGZ(context.Background(), bytes.NewReader(raw), archive.StreamConfig{
		StageDir:     stageDir,
		FlushBytes:   8192,
		HardCapBytes: 12288,
	})
	if err == nil || !strings.Contains(err.Error(), "STAGE_HARD_CAP_BYTES") {
		t.Fatalf("expected STAGE_HARD_CAP_BYTES error, got %v", err)
	}
}

func TestStreamExtractTGZ_SkipEntriesFastForward(t *testing.T) {
	stageDir := t.TempDir()
	raw := buildTGZ(t, []tarSpec{
		{name: "Takeout/AlbumA/1.jpg", body: []byte("m1")},
		{name: "Takeout/AlbumA/1.jpg.supplemental-metadata.json", body: []byte(`{"title":"1.jpg"}`)},
		{name: "Takeout/AlbumA/2.jpg", body: []byte("m2")},
		{name: "Takeout/AlbumA/2.jpg.supplemental-metadata.json", body: []byte(`{"title":"2.jpg"}`)},
	})

	// Simulate emptyDir wipe before resuming with SkipEntries=2:
	// Entry 1 (1.jpg) must be discarded; Entry 2 (1.jpg...json) must be restored;
	// Entries 3 and 4 must be staged and uploaded.
	var uploadedFiles []string
	res, err := archive.StreamExtractTGZ(context.Background(), bytes.NewReader(raw), archive.StreamConfig{
		StageDir:     stageDir,
		FlushBytes:   1 << 20,
		HardCapBytes: 2 << 20,
		SkipEntries:  2,
		OnUpload: func(ctx context.Context) error {
			return filepath.WalkDir(stageDir, func(p string, d os.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				rel, _ := filepath.Rel(stageDir, p)
				uploadedFiles = append(uploadedFiles, filepath.ToSlash(rel))
				return nil
			})
		},
	})
	if err != nil {
		t.Fatalf("StreamExtractTGZ resume failed: %v", err)
	}
	if res.MediaStaged != 1 {
		t.Fatalf("expected 1 new media staged after SkipEntries=2, got %d", res.MediaStaged)
	}
	joined := strings.Join(uploadedFiles, ",")
	if strings.Contains(joined, "1.jpg,") || strings.Contains(joined, "/1.jpg") && !strings.Contains(joined, "1.jpg.supplemental-metadata.json") {
		t.Fatalf("committed media 1.jpg should not have been re-staged: %v", uploadedFiles)
	}
	if !strings.Contains(joined, "1.jpg.supplemental-metadata.json") || !strings.Contains(joined, "Takeout/AlbumA/2.jpg") {
		t.Fatalf("expected restored sidecar + remaining media, got %v", uploadedFiles)
	}
}

func TestStreamExtractTGZ_DryRunCleanupPolicy(t *testing.T) {
	raw := buildTGZ(t, []tarSpec{
		{name: "Takeout/Photos/1.jpg", body: []byte("m1")},
	})

	t.Run("dry_run_cleans_stage_by_default", func(t *testing.T) {
		stageDir := t.TempDir()
		commits := 0
		_, err := archive.StreamExtractTGZ(context.Background(), bytes.NewReader(raw), archive.StreamConfig{
			StageDir:     stageDir,
			FlushBytes:   1 << 20,
			HardCapBytes: 2 << 20,
			DryRun:       true,
			KeepStage:    false,
			OnCommit:     func(int64) error { commits++; return nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		if commits != 0 {
			t.Fatalf("dry-run must not call OnCommit, got %d", commits)
		}
		if _, err := os.Stat(filepath.Join(stageDir, "Takeout/Photos/1.jpg")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected dry-run media to be removed when KeepStage=false, stat=%v", err)
		}
	})

	t.Run("dry_run_keep_stage_retains_media", func(t *testing.T) {
		stageDir := t.TempDir()
		_, err := archive.StreamExtractTGZ(context.Background(), bytes.NewReader(raw), archive.StreamConfig{
			StageDir:     stageDir,
			FlushBytes:   1 << 20,
			HardCapBytes: 2 << 20,
			DryRun:       true,
			KeepStage:    true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(stageDir, "Takeout/Photos/1.jpg")); err != nil {
			t.Fatalf("expected KeepStage=true to retain media: %v", err)
		}
	})
}

func TestStreamExtractTGZ_AbortUpstreamBeforeClose(t *testing.T) {
	// Construct a stream large enough that pgzip's lookahead blocks on the pipe
	// until AbortUpstream cancels the upstream writer.
	raw := buildTGZ(t, []tarSpec{
		{name: "Takeout/Photos/1.jpg", body: bytes.Repeat([]byte("a"), 64*1024)},
		{name: "Takeout/badlink", typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
		{name: "Takeout/Photos/2.jpg", body: bytes.Repeat([]byte("b"), 256*1024)},
	})

	pr, pw := io.Pipe()
	abortCh := make(chan struct{})
	var abortOnce sync.Once
	var aborted atomic.Bool
	triggerAbort := func() {
		aborted.Store(true)
		abortOnce.Do(func() { close(abortCh) })
		_ = pw.CloseWithError(errors.New("aborted upstream"))
	}

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		// Write in 16 KiB chunks so the pipe blocks mid-stream if AbortUpstream didn't fire.
		for off := 0; off < len(raw); off += 16 * 1024 {
			end := min(off+16*1024, len(raw))
			select {
			case <-abortCh:
				return
			default:
			}
			if _, err := pw.Write(raw[off:end]); err != nil {
				return
			}
		}
		<-abortCh
	}()

	done := make(chan error, 1)
	go func() {
		_, err := archive.StreamExtractTGZ(context.Background(), pr, archive.StreamConfig{
			StageDir:      t.TempDir(),
			FlushBytes:    1 << 20,
			HardCapBytes:  2 << 20,
			AbortUpstream: triggerAbort,
		})
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected symlink error from StreamExtractTGZ")
		}
	case <-time.After(3 * time.Second):
		triggerAbort()
		t.Fatal("StreamExtractTGZ hung waiting for upstream pipe instead of calling AbortUpstream before gr.Close()")
	}

	if !aborted.Load() {
		t.Fatal("expected AbortUpstream to be invoked on mid-stream error")
	}
	<-writerDone
}
