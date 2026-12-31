package state

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const StageBatchMarkerFile = ".stage-batch"

// PrepareStageDir prepares stageDir for processing batchID.
// It always deletes any stale non-.json media files from stageDir.
// If .stage-batch is missing or belongs to another batch, it clears stageDir contents
// completely and restores completed chunks' .json sidecars from bundlePath (if present).
func PrepareStageDir(stageDir, bundlePath, batchID string, restoreBundle bool) error {
	if err := os.MkdirAll(stageDir, 0o775); err != nil {
		return fmt.Errorf("create stage dir %s: %w", stageDir, err)
	}

	markerPath := filepath.Join(stageDir, StageBatchMarkerFile)
	markerBytes, err := os.ReadFile(markerPath)
	markerMatches := err == nil && strings.TrimSpace(string(markerBytes)) == batchID

	if !markerMatches {
		if err := ClearDirContents(stageDir); err != nil {
			return fmt.Errorf("reset stage dir %s: %w", stageDir, err)
		}
		if restoreBundle && bundlePath != "" {
			if _, statErr := os.Stat(bundlePath); statErr == nil {
				if err := RestoreSidecarBundle(bundlePath, stageDir, batchID); err != nil {
					return fmt.Errorf("restore sidecar bundle %s: %w", bundlePath, err)
				}
			} else if !errors.Is(statErr, os.ErrNotExist) {
				return fmt.Errorf("stat sidecar bundle %s: %w", bundlePath, statErr)
			}
		}
		if err := writeAtomic(markerPath, []byte(batchID+"\n"), 0o664); err != nil {
			return fmt.Errorf("write stage batch marker: %w", err)
		}
		return nil
	}

	// Marker matches active batch: purge any non-.json media files while keeping retained .json sidecars.
	if err := purgeNonJSONMedia(stageDir); err != nil {
		return fmt.Errorf("purge stale media in %s: %w", stageDir, err)
	}
	return nil
}

// ClearDirContents deletes all entries inside dir without removing dir itself.
func ClearDirContents(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func purgeNonJSONMedia(stageDir string) error {
	err := filepath.WalkDir(stageDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == stageDir {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if d.Name() == StageBatchMarkerFile || IsJSONSidecar(d.Name()) {
			return nil
		}
		return os.Remove(p)
	})
	if err != nil {
		return err
	}
	return removeEmptySubdirs(stageDir)
}

func removeEmptySubdirs(root string) error {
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

// IsJSONSidecar reports whether filename is a JSON sidecar file.
func IsJSONSidecar(name string) bool {
	return strings.HasSuffix(strings.ToLower(name), ".json")
}

// SaveSidecarBundle atomically archives all .json sidecars in stageDir into bundlePath.
func SaveSidecarBundle(stageDir, bundlePath, batchID string) error {
	if err := os.MkdirAll(filepath.Dir(bundlePath), 0o775); err != nil {
		return fmt.Errorf("create bundle dir: %w", err)
	}
	tmp := bundlePath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o664)
	if err != nil {
		return fmt.Errorf("open temp bundle %s: %w", tmp, err)
	}

	cleanup := true
	defer func() {
		if cleanup {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()

	bw := bufio.NewWriterSize(f, 256*1024)
	gw := gzip.NewWriter(bw)
	tw := tar.NewWriter(gw)

	// Record batchID inside the bundle so cross-batch restores are prevented.
	markerData := []byte(batchID + "\n")
	if err := tw.WriteHeader(&tar.Header{
		Name:     StageBatchMarkerFile,
		Mode:     0o664,
		Size:     int64(len(markerData)),
		Typeflag: tar.TypeReg,
	}); err != nil {
		return fmt.Errorf("write bundle marker header: %w", err)
	}
	if _, err := tw.Write(markerData); err != nil {
		return fmt.Errorf("write bundle marker: %w", err)
	}

	err = filepath.WalkDir(stageDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == stageDir || d.IsDir() {
			return nil
		}
		if !IsJSONSidecar(d.Name()) {
			return nil
		}
		rel, err := filepath.Rel(stageDir, p)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		hdr := &tar.Header{
			Name:     filepath.ToSlash(rel),
			Mode:     0o664,
			Size:     info.Size(),
			ModTime:  info.ModTime(),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		sf, err := os.Open(p)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(tw, sf)
		closeErr := sf.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
	if err != nil {
		return fmt.Errorf("archive sidecars: %w", err)
	}
	if err := tw.Close(); err != nil {
		return fmt.Errorf("close tar writer: %w", err)
	}
	if err := gw.Close(); err != nil {
		return fmt.Errorf("close gzip writer: %w", err)
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("flush bundle buffer: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync temp bundle: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temp bundle: %w", err)
	}
	if err := os.Rename(tmp, bundlePath); err != nil {
		return fmt.Errorf("rename bundle %s -> %s: %w", tmp, bundlePath, err)
	}
	cleanup = false
	return nil
}

// RestoreSidecarBundle extracts .json sidecars from bundlePath into stageDir if bundle matches batchID.
func RestoreSidecarBundle(bundlePath, stageDir, batchID string) error {
	f, err := os.Open(bundlePath)
	if err != nil {
		return err
	}
	defer f.Close()

	gr, err := gzip.NewReader(bufio.NewReaderSize(f, 256*1024))
	if err != nil {
		return fmt.Errorf("open gzip bundle: %w", err)
	}
	defer gr.Close()

	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read bundle tar: %w", err)
		}
		clean := filepath.Clean(filepath.FromSlash(hdr.Name))
		if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			return fmt.Errorf("unsafe path in sidecar bundle: %q", hdr.Name)
		}
		if hdr.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(filepath.Join(stageDir, clean), 0o775); err != nil {
				return err
			}
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if clean == StageBatchMarkerFile {
			b, err := io.ReadAll(io.LimitReader(tr, 4096))
			if err != nil {
				return err
			}
			if bundleBatch := strings.TrimSpace(string(b)); bundleBatch != "" && batchID != "" && bundleBatch != batchID {
				// Bundle belongs to a different batch; stop restoring.
				return nil
			}
			continue
		}
		if !IsJSONSidecar(clean) {
			continue
		}
		target := filepath.Join(stageDir, clean)
		if err := os.MkdirAll(filepath.Dir(target), 0o775); err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o664)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, tr)
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
	}
	if err := gr.Close(); err != nil {
		return fmt.Errorf("verify bundle gzip trailer: %w", err)
	}
	return nil
}
