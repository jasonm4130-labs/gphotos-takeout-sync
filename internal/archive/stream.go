package archive

import (
	"archive/tar"
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/klauspost/pgzip"

	"github.com/jasonm4130-labs/gphotos-takeout-sync/internal/state"
)

// BlockBytes returns the 4 KiB block-rounded disk usage estimate for a file of size bytes.
func BlockBytes(size int64) int64 {
	if size <= 0 {
		return 4096
	}
	return ((size + 4095) / 4096) * 4096
}

// StreamConfig configures bounded micro-batch extraction of a .tgz/.tar.gz stream.
type StreamConfig struct {
	StageDir         string
	FlushBytes       int64
	HardCapBytes     int64
	SkipEntries      int64
	DryRun           bool
	KeepStage        bool
	AbortUpstream    func()
	ValidateUpstream func() error
	OnUpload         func(ctx context.Context) error
	OnCommit         func(committedEntryIndex int64) error
}

// StreamResult summarizes a completed .tgz/.tar.gz stream extraction.
type StreamResult struct {
	TotalEntries int64
	MediaStaged  int64
	JSONRetained int64
	Flushes      int
}

// StreamExtractTGZ decompresses r via pgzip and streams tar entries into StageDir in bounded micro-batches.
func StreamExtractTGZ(ctx context.Context, r io.Reader, cfg StreamConfig) (StreamResult, error) {
	var res StreamResult
	if cfg.StageDir == "" {
		return res, errors.New("stage dir is empty")
	}
	if cfg.FlushBytes <= 0 || cfg.HardCapBytes <= 0 {
		return res, errors.New("flush and hard-cap thresholds must be positive")
	}
	if err := os.MkdirAll(cfg.StageDir, 0o775); err != nil {
		return res, fmt.Errorf("create stage dir %s: %w", cfg.StageDir, err)
	}

	jsonBlocks, retainedJSONBytes, err := scanRetainedJSON(cfg.StageDir)
	if err != nil {
		return res, fmt.Errorf("scan retained sidecars in %s: %w", cfg.StageDir, err)
	}

	wb := NewWritebackTracker()
	defer func() {
		_ = wb.Flush()
	}()

	br := bufio.NewReaderSize(r, 256*1024)
	gr, err := pgzip.NewReader(br)
	if err != nil {
		return res, fmt.Errorf("open gzip stream: %w", err)
	}
	grClosed := false
	defer func() {
		if !grClosed {
			if cfg.AbortUpstream != nil {
				cfg.AbortUpstream()
			}
			_ = gr.Close()
		}
	}()

	tr := tar.NewReader(gr)
	copyBuf := make([]byte, 256*1024)

	var (
		entryIndex       int64
		stagedBytes      = retainedJSONBytes
		stagedMediaCount int64
		stagedMediaFiles []string
		lastDir          string
	)

	flushBatch := func(committedIdx int64) error {
		if err := wb.Flush(); err != nil {
			return fmt.Errorf("flush staged file writeback: %w", err)
		}
		if cfg.OnUpload != nil {
			if err := cfg.OnUpload(ctx); err != nil {
				return err
			}
		}
		if !(cfg.DryRun && cfg.KeepStage) {
			for _, fpath := range stagedMediaFiles {
				if err := os.Remove(fpath); err != nil && !errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("remove flushed media %s: %w", fpath, err)
				}
			}
			_ = pruneEmptyDirs(cfg.StageDir)
			stagedBytes = retainedJSONBytes
		}
		stagedMediaFiles = stagedMediaFiles[:0]
		stagedMediaCount = 0
		lastDir = ""
		res.Flushes++
		if cfg.OnCommit != nil && !cfg.DryRun {
			if err := cfg.OnCommit(committedIdx); err != nil {
				return fmt.Errorf("commit checkpoint at entry %d: %w", committedIdx, err)
			}
		}
		return nil
	}

	for {
		if err := ctx.Err(); err != nil {
			return res, err
		}

		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return res, fmt.Errorf("read tar header at entry %d: %w", entryIndex+1, err)
		}
		entryIndex++

		cleanRel, target, err := sanitizeTarPath(cfg.StageDir, hdr.Name)
		if err != nil {
			return res, err
		}
		if cleanRel == "." && hdr.Typeflag != tar.TypeDir {
			return res, fmt.Errorf("unsafe tar entry %q: non-directory entry at root path", hdr.Name)
		}

		switch hdr.Typeflag {
		case tar.TypeSymlink, tar.TypeLink, tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return res, fmt.Errorf("unsafe tar entry %q: unsupported type %q", hdr.Name, string(hdr.Typeflag))
		case tar.TypeDir:
			if cleanRel == "." {
				continue
			}
			if entryIndex <= cfg.SkipEntries {
				continue
			}
			if err := ensureWritableDir(target); err != nil {
				return res, err
			}
			continue
		case tar.TypeReg, tar.TypeRegA:
			// Allowed regular file entry; continue below.
		default:
			return res, fmt.Errorf("unsupported tar entry %q: type %q", hdr.Name, string(hdr.Typeflag))
		}

		isJSON := state.IsJSONSidecar(cleanRel)

		// Fast-forward already-committed entries (1..SkipEntries).
		if entryIndex <= cfg.SkipEntries {
			if isJSON {
				if _, exists := jsonBlocks[target]; !exists {
					if _, statErr := os.Stat(target); errors.Is(statErr, os.ErrNotExist) {
						if err := writeExtractedFile(target, tr, hdr.Size, copyBuf, wb); err != nil {
							return res, fmt.Errorf("extract fast-forward json %q: %w", hdr.Name, err)
						}
						b := BlockBytes(hdr.Size)
						jsonBlocks[target] = b
						retainedJSONBytes += b
						stagedBytes += b
						res.JSONRetained++
						continue
					}
				}
			}
			if _, err := io.CopyBuffer(io.Discard, tr, copyBuf); err != nil {
				return res, fmt.Errorf("skip entry %d (%q): %w", entryIndex, hdr.Name, err)
			}
			continue
		}

		entryBlocks := BlockBytes(hdr.Size)

		// Evaluate flush triggers ONLY immediately before writing a media entry.
		if !isJSON {
			curDir := filepath.Dir(cleanRel)
			if stagedMediaCount > 0 && stagedBytes >= cfg.FlushBytes && curDir != lastDir {
				if err := flushBatch(entryIndex - 1); err != nil {
					return res, err
				}
			} else if stagedMediaCount > 0 && stagedBytes+entryBlocks > cfg.HardCapBytes {
				if err := flushBatch(entryIndex - 1); err != nil {
					return res, err
				}
			}

			if stagedBytes+entryBlocks > cfg.HardCapBytes {
				return res, fmt.Errorf(
					"single archive entry %q (%d bytes, %d block bytes) plus retained sidecars (%d bytes) exceeds STAGE_HARD_CAP_BYTES (%d)",
					hdr.Name, hdr.Size, entryBlocks, retainedJSONBytes, cfg.HardCapBytes,
				)
			}
		}

		if err := writeExtractedFile(target, tr, hdr.Size, copyBuf, wb); err != nil {
			return res, fmt.Errorf("extract %q: %w", hdr.Name, err)
		}

		if isJSON {
			prev := jsonBlocks[target]
			jsonBlocks[target] = entryBlocks
			delta := entryBlocks - prev
			retainedJSONBytes += delta
			stagedBytes += delta
			res.JSONRetained++
		} else {
			stagedMediaFiles = append(stagedMediaFiles, target)
			stagedMediaCount++
			stagedBytes += entryBlocks
			lastDir = filepath.Dir(cleanRel)
			res.MediaStaged++
		}
	}

	// Drain remaining gzip bytes and validate CRC32/ISIZE trailer via Close().
	if _, err := io.CopyBuffer(io.Discard, gr, copyBuf); err != nil {
		return res, fmt.Errorf("drain gzip trailer: %w", err)
	}
	grClosed = true
	if err := gr.Close(); err != nil {
		return res, fmt.Errorf("verify gzip trailer: %w", err)
	}
	if cfg.ValidateUpstream != nil {
		if err := cfg.ValidateUpstream(); err != nil {
			return res, err
		}
	}

	if err := wb.Flush(); err != nil {
		return res, fmt.Errorf("flush staged file writeback: %w", err)
	}

	if stagedMediaCount > 0 {
		if err := flushBatch(entryIndex); err != nil {
			return res, err
		}
	}

	res.TotalEntries = entryIndex
	return res, nil
}

func sanitizeTarPath(stageDir, rawName string) (string, string, error) {
	if rawName == "" {
		return "", "", errors.New("unsafe tar entry: empty path")
	}
	if strings.HasPrefix(rawName, "/") || filepath.IsAbs(rawName) {
		return "", "", fmt.Errorf("unsafe tar entry %q: absolute path", rawName)
	}
	clean := filepath.Clean(filepath.FromSlash(rawName))
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("unsafe tar entry %q: path traversal", rawName)
	}
	if clean == state.StageBatchMarkerFile {
		return "", "", fmt.Errorf("unsafe tar entry %q: reserved marker name", rawName)
	}
	target := filepath.Join(stageDir, clean)
	relCheck, err := filepath.Rel(stageDir, target)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", "", fmt.Errorf("unsafe tar entry %q: escapes stage directory", rawName)
	}
	return clean, target, nil
}

func ensureWritableDir(dir string) error {
	if err := os.MkdirAll(dir, 0o775); err != nil {
		return fmt.Errorf("create dir %s: %w", dir, err)
	}
	info, err := os.Stat(dir)
	if err == nil && info.Mode().Perm()&0o700 != 0o700 {
		_ = os.Chmod(dir, 0o775)
	}
	return nil
}

func writeExtractedFile(target string, r io.Reader, size int64, copyBuf []byte, wb *WritebackTracker) error {
	if err := ensureWritableDir(filepath.Dir(target)); err != nil {
		return err
	}
	// Unlink any pre-existing file (including read-only files) before recreating.
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("unlink existing %s: %w", target, err)
	}
	f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o664)
	if err != nil {
		return err
	}
	_, copyErr := io.CopyBuffer(f, r, copyBuf)
	if copyErr != nil {
		_ = f.Close()
		_ = os.Remove(target)
		return copyErr
	}
	if err := wb.Track(f, size); err != nil {
		return err
	}
	return nil
}

func scanRetainedJSON(stageDir string) (map[string]int64, int64, error) {
	blocks := make(map[string]int64)
	var total int64
	err := filepath.WalkDir(stageDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == stageDir || d.IsDir() {
			return nil
		}
		if !state.IsJSONSidecar(d.Name()) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		b := BlockBytes(info.Size())
		blocks[p] = b
		total += b
		return nil
	})
	return blocks, total, err
}

func pruneEmptyDirs(root string) error {
	var dirs []string
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p != root && d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	}); err != nil {
		return err
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		entries, err := os.ReadDir(dirs[i])
		if err == nil && len(entries) == 0 {
			_ = os.Remove(dirs[i])
		}
	}
	return nil
}
