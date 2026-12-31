package sync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	gosync "sync"
	"time"

	"github.com/jasonm4130-labs/gphotos-takeout-sync/internal/archive"
	"github.com/jasonm4130-labs/gphotos-takeout-sync/internal/config"
	"github.com/jasonm4130-labs/gphotos-takeout-sync/internal/immichgo"
	"github.com/jasonm4130-labs/gphotos-takeout-sync/internal/rclone"
	"github.com/jasonm4130-labs/gphotos-takeout-sync/internal/state"
)

// Options customizes logging and clock behavior for RunWithOptions.
type Options struct {
	LogOut io.Writer
	Now    func() time.Time
}

type archiveItem struct {
	RelPath       string
	LocalFullPath string
	Size          int64
	ModTime       string
	Digest        string
	BatchID       string
	Kind          rclone.ArchiveKind
}

type batchGroup struct {
	ID       string
	Archives []archiveItem
}

// Run executes the Takeout sync pipeline using standard output and system time.
func Run(ctx context.Context, cfg config.Config) error {
	return RunWithOptions(ctx, cfg, Options{})
}

// RunWithOptions executes the Takeout sync pipeline with optional logger and clock overrides.
func RunWithOptions(ctx context.Context, cfg config.Config, opts Options) (runErr error) {
	logOut := opts.LogOut
	if logOut == nil {
		logOut = os.Stdout
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logf := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		_, _ = fmt.Fprintf(logOut, "%s [gphotos-sync] %s\n", nowFn().UTC().Format(time.RFC3339), msg)
	}

	if err := cfg.EnsureDirs(); err != nil {
		return err
	}

	metricsPath := filepath.Join(cfg.StateDir, "metrics")
	checkpointPath := filepath.Join(cfg.StateDir, "checkpoint.json")
	sidecarBundlePath := filepath.Join(cfg.StateDir, "batch-sidecars.tar.gz")
	importLogPath := filepath.Join(cfg.StateDir, "last-import.log")
	lockPath := filepath.Join(cfg.StateDir, "sync.lock")

	priorLastSuccess := state.ReadPriorLastSuccess(metricsPath)

	var totalImported int64
	var newlyImportedChunks int
	var directLocal bool
	var lock *state.Lock
	var importLogFile *os.File

	defer func() {
		if importLogFile != nil {
			_ = importLogFile.Sync()
			_ = importLogFile.Close()
		}
		if lock != nil {
			if pruneErr := immichgo.PruneCacheLogs(cfg.CacheDir); pruneErr != nil {
				logf("warning: prune cache logs: %v", pruneErr)
			}
		}
		nowUnix := nowFn().Unix()
		if runErr != nil {
			if mErr := state.WriteMetrics(metricsPath, state.Metrics{
				ExitCode:       1,
				AssetsImported: totalImported,
				LastSuccess:    priorLastSuccess,
				LastRun:        nowUnix,
			}); mErr != nil {
				logf("warning: write failure metrics: %v", mErr)
			}
		} else {
			lastSuccess := priorLastSuccess
			if !cfg.DryRun && (directLocal || newlyImportedChunks > 0) {
				lastSuccess = nowUnix
			}
			if mErr := state.WriteMetrics(metricsPath, state.Metrics{
				ExitCode:       0,
				AssetsImported: totalImported,
				LastSuccess:    lastSuccess,
				LastRun:        nowUnix,
			}); mErr != nil {
				runErr = fmt.Errorf("write metrics: %w", mErr)
			}
		}
		if lock != nil {
			if relErr := lock.Release(); relErr != nil {
				logf("warning: release lock: %v", relErr)
			}
		}
	}()

	var err error
	lock, err = state.AcquireLock(lockPath)
	if err != nil {
		return err
	}

	apiKey, err := config.ReadSecret(cfg.ImmichAPIKeyFile)
	if err != nil {
		return fmt.Errorf("missing immich api key: %w", err)
	}

	importLogFile, err = os.OpenFile(importLogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o664)
	if err != nil {
		return fmt.Errorf("open import log %s: %w", importLogPath, err)
	}

	runner := immichgo.Runner{
		Bin:             cfg.ImmichGoBin,
		Server:          cfg.ImmichServer,
		APIKey:          apiKey,
		ConcurrentTasks: cfg.ImmichConcurrentTasks,
		DryRun:          cfg.DryRun,
		WorkDir:         cfg.WorkDir,
		CacheDir:        cfg.CacheDir,
		LogOutput:       logOut,
		ImportLogWriter: importLogFile,
	}

	if cfg.DryRun {
		logf("DRY RUN — no assets will be written and checkpoints will not advance")
	}

	var (
		archives []archiveItem
		rcClient rclone.Client
	)

	switch cfg.Source {
	case "drive":
		if _, err := config.ReadSecret(cfg.RcloneConfFile); err != nil {
			return fmt.Errorf("missing rclone conf: %w", err)
		}
		rcClient = rclone.Client{
			Bin:        cfg.RcloneBin,
			ConfigPath: cfg.RcloneConfFile,
			Remote:     cfg.RcloneRemote,
		}
		logf("listing archives in %s", cfg.RcloneRemote)
		remoteFiles, err := rcClient.ListArchives(ctx)
		if err != nil {
			return err
		}
		if len(remoteFiles) == 0 {
			return fmt.Errorf("no .tgz/.tar.gz/.zip in %s — nothing to import", cfg.RcloneRemote)
		}
		for _, rf := range remoteFiles {
			archives = append(archives, archiveItem{
				RelPath: rf.Path,
				Size:    rf.Size,
				ModTime: rf.ModTime,
				Digest:  rf.Digest,
				BatchID: rf.BatchID,
				Kind:    rf.Kind,
			})
		}
	case "local":
		info, err := os.Stat(cfg.LocalPath)
		if err != nil {
			return fmt.Errorf("local path %s not found: %w", cfg.LocalPath, err)
		}
		if !info.IsDir() {
			kind, ok := rclone.ArchiveKindForPath(cfg.LocalPath)
			if !ok {
				return fmt.Errorf("unsupported local file %s (want .tgz/.tar.gz/.zip or directory)", cfg.LocalPath)
			}
			if kind == rclone.KindZIP {
				directLocal = true
				logf("immich-go import from %s", cfg.LocalPath)
				n, err := runner.Upload(ctx, cfg.LocalPath)
				totalImported += n
				if err != nil {
					return err
				}
				logf("DONE (imported≈%d)", totalImported)
				return nil
			}
			rel := filepath.Base(cfg.LocalPath)
			archives = []archiveItem{{
				RelPath:       rel,
				LocalFullPath: cfg.LocalPath,
				Size:          info.Size(),
				ModTime:       info.ModTime().UTC().Format(time.RFC3339Nano),
				BatchID:       state.DeriveBatchID(rel),
				Kind:          kind,
			}}
		} else {
			localTGZs, err := discoverLocalTGZs(cfg.LocalPath)
			if err != nil {
				return err
			}
			if len(localTGZs) == 0 {
				// Extracted directory or .zip files: bypass chunk checkpointing and invoke immich-go directly.
				directLocal = true
				logf("immich-go import from %s", cfg.LocalPath)
				n, err := runner.Upload(ctx, cfg.LocalPath)
				totalImported += n
				if err != nil {
					return err
				}
				logf("DONE (imported≈%d)", totalImported)
				return nil
			}
			archives = localTGZs
		}
	default:
		return fmt.Errorf("unknown source %q (want drive|local)", cfg.Source)
	}

	cp, err := state.LoadCheckpoint(checkpointPath)
	if err != nil {
		return err
	}

	batches := groupArchivesByBatch(archives)
	for _, batch := range batches {
		if err := ctx.Err(); err != nil {
			return err
		}

		existingBatch := cp.GetBatch(cfg.Source, batch.ID)
		allCompleted := true
		for _, a := range batch.Archives {
			var cs *state.ChunkState
			if existingBatch != nil {
				cs = existingBatch.Chunks[a.RelPath]
			}
			if cs != nil && !state.IdentityMatches(cs, a.Size, a.ModTime, a.Digest) {
				logf("chunk %s metadata changed; resetting checkpoint state", a.RelPath)
				cs.Status = "pending"
				cs.EntriesCommitted = 0
				cs.AssetsImported = 0
				cs.CompletedAt = ""
				cs.Size = a.Size
				cs.ModTime = a.ModTime
				cs.Digest = a.Digest
				if existingBatch.Status == "completed" {
					existingBatch.Status = "in_progress"
					existingBatch.CompletedAt = ""
				}
			}
			if !state.IsChunkCompleted(cs, a.Size, a.ModTime, a.Digest) {
				allCompleted = false
			}
		}

		if allCompleted {
			if existingBatch != nil && existingBatch.Status != "completed" && !cfg.DryRun {
				existingBatch.Status = "completed"
				existingBatch.CompletedAt = nowFn().UTC().Format(time.RFC3339)
				if err := state.SaveCheckpoint(checkpointPath, cp); err != nil {
					return err
				}
				if !(cfg.DryRun && cfg.KeepStage) {
					_ = state.ClearDirContents(cfg.StageDir)
				}
				_ = os.Remove(sidecarBundlePath)
			}
			logf("skipping already-completed batch %s (%d chunks)", batch.ID, len(batch.Archives))
			continue
		}

		batchState := cp.EnsureBatch(cfg.Source, batch.ID, nowFn().UTC().Format(time.RFC3339))
		if batchState.Status == "completed" {
			batchState.Status = "in_progress"
			batchState.CompletedAt = ""
		}

		restoreBundle := batchState.Status == "in_progress"
		if err := state.PrepareStageDir(cfg.StageDir, sidecarBundlePath, batch.ID, restoreBundle); err != nil {
			return err
		}

		for idx, a := range batch.Archives {
			if err := ctx.Err(); err != nil {
				return err
			}

			cs := batchState.Chunks[a.RelPath]
			if state.IsChunkCompleted(cs, a.Size, a.ModTime, a.Digest) {
				logf("skipping completed chunk %s", a.RelPath)
				continue
			}

			if cs == nil {
				cs = &state.ChunkState{
					Path:    a.RelPath,
					Size:    a.Size,
					ModTime: a.ModTime,
					Digest:  a.Digest,
					Status:  "in_progress",
				}
				batchState.Chunks[a.RelPath] = cs
			} else {
				cs.Path = a.RelPath
				cs.Size = a.Size
				cs.ModTime = a.ModTime
				cs.Digest = a.Digest
				cs.Status = "in_progress"
			}

			if !cfg.DryRun {
				if err := state.SaveCheckpoint(checkpointPath, cp); err != nil {
					return err
				}
			}

			logf("processing batch=%s chunk=%s (%d/%d, skip_entries=%d)", batch.ID, a.RelPath, idx+1, len(batch.Archives), cs.EntriesCommitted)

			switch a.Kind {
			case rclone.KindTGZ:
				var (
					reader           io.Reader
					abortUpstream    func()
					cleanupStream    func()
					validateUpstream func() error
					totalEntries     int64
				)
				if cfg.Source == "drive" {
					streamCtx, cancelStream := context.WithCancel(ctx)
					catStream, err := rcClient.OpenCat(streamCtx, a.RelPath)
					if err != nil {
						cancelStream()
						return err
					}
					waited := false
					var closeOnce gosync.Once
					abortUpstream = func() {
						cancelStream()
						closeOnce.Do(func() {
							_ = catStream.Close()
						})
					}
					cleanupStream = func() {
						cancelStream()
						if !waited {
							closeOnce.Do(func() {
								_ = catStream.Close()
							})
						}
					}
					validateUpstream = func() error {
						waited = true
						return catStream.Wait()
					}
					reader = catStream
				} else {
					f, err := os.Open(a.LocalFullPath)
					if err != nil {
						return fmt.Errorf("open local archive %s: %w", a.LocalFullPath, err)
					}
					var closeOnce gosync.Once
					closeFile := func() {
						closeOnce.Do(func() {
							archive.DropReadFileCache(f)
							_ = f.Close()
						})
					}
					abortUpstream = closeFile
					cleanupStream = closeFile
					reader = f
				}

				funcErr := func() error {
					defer cleanupStream()
					var pendingBatchImported int64
					streamRes, err := archive.StreamExtractTGZ(ctx, reader, archive.StreamConfig{
						StageDir:         cfg.StageDir,
						FlushBytes:       cfg.StageFlushBytes,
						HardCapBytes:     cfg.StageHardCapBytes,
						SkipEntries:      cs.EntriesCommitted,
						DryRun:           cfg.DryRun,
						KeepStage:        cfg.KeepStage,
						AbortUpstream:    abortUpstream,
						ValidateUpstream: validateUpstream,
						OnUpload: func(uCtx context.Context) error {
							n, upErr := runner.Upload(uCtx, cfg.StageDir)
							pendingBatchImported = n
							totalImported += n
							return upErr
						},
						OnCommit: func(committedIdx int64) error {
							cs.EntriesCommitted = committedIdx
							cs.AssetsImported += pendingBatchImported
							pendingBatchImported = 0
							return state.SaveCheckpoint(checkpointPath, cp)
						},
					})
					if err != nil {
						return err
					}
					totalEntries = streamRes.TotalEntries
					return nil
				}()
				if funcErr != nil {
					return funcErr
				}
				cs.EntriesCommitted = totalEntries

			case rclone.KindZIP:
				zipPath := a.LocalFullPath
				removeAfter := false
				if cfg.Source == "drive" {
					zipPath = filepath.Join(cfg.StageDir, filepath.Base(a.RelPath))
					if err := rcClient.CopyTo(ctx, a.RelPath, zipPath); err != nil {
						return err
					}
					if f, err := os.Open(zipPath); err == nil {
						archive.DropReadFileCache(f)
						_ = f.Close()
					}
					removeAfter = !(cfg.DryRun && cfg.KeepStage)
				}
				n, err := runner.Upload(ctx, zipPath)
				totalImported += n
				cs.AssetsImported += n
				if removeAfter {
					_ = os.Remove(zipPath)
				}
				if err != nil {
					return err
				}
			default:
				return fmt.Errorf("unsupported archive kind %q for %s", a.Kind, a.RelPath)
			}

			newlyImportedChunks++
			if !cfg.DryRun {
				cs.Status = "completed"
				cs.CompletedAt = nowFn().UTC().Format(time.RFC3339)
				if err := state.SaveCheckpoint(checkpointPath, cp); err != nil {
					return err
				}
				if idx < len(batch.Archives)-1 {
					if err := state.SaveSidecarBundle(cfg.StageDir, sidecarBundlePath, batch.ID); err != nil {
						return err
					}
				}
			}
		}

		if !cfg.DryRun {
			batchState.Status = "completed"
			batchState.CompletedAt = nowFn().UTC().Format(time.RFC3339)
			if err := state.SaveCheckpoint(checkpointPath, cp); err != nil {
				return err
			}
			if !cfg.KeepStage {
				if err := state.ClearDirContents(cfg.StageDir); err != nil {
					return fmt.Errorf("clear stage dir after batch %s: %w", batch.ID, err)
				}
			}
			if err := os.Remove(sidecarBundlePath); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("remove sidecar bundle: %w", err)
			}
		}
		logf("completed batch %s", batch.ID)
	}

	logf("DONE (imported≈%d, chunks=%d)", totalImported, newlyImportedChunks)
	return nil
}

func discoverLocalTGZs(root string) ([]archiveItem, error) {
	var items []archiveItem
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		kind, ok := rclone.ArchiveKindForPath(p)
		if !ok || kind != rclone.KindTGZ {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		items = append(items, archiveItem{
			RelPath:       relSlash,
			LocalFullPath: p,
			Size:          info.Size(),
			ModTime:       info.ModTime().UTC().Format(time.RFC3339Nano),
			BatchID:       state.DeriveBatchID(relSlash),
			Kind:          kind,
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scan local path %s: %w", root, err)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].BatchID != items[j].BatchID {
			return items[i].BatchID < items[j].BatchID
		}
		return items[i].RelPath < items[j].RelPath
	})
	return items, nil
}

func groupArchivesByBatch(items []archiveItem) []batchGroup {
	var groups []batchGroup
	idxByBatch := make(map[string]int)
	for _, it := range items {
		idx, ok := idxByBatch[it.BatchID]
		if !ok {
			idx = len(groups)
			idxByBatch[it.BatchID] = idx
			groups = append(groups, batchGroup{ID: it.BatchID})
		}
		groups[idx].Archives = append(groups[idx].Archives, it)
	}
	return groups
}
