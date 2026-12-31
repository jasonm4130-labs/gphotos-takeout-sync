package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

const CheckpointVersion = 1

var takeoutBatchRe = regexp.MustCompile(`(?i)^(takeout-\d{8}T\d{6}Z)(?:-\d+)?-\d+\.(?:tgz|tar\.gz|zip)$`)

// Checkpoint stores incremental Takeout import progress across runs.
type Checkpoint struct {
	Version int                     `json:"version"`
	Sources map[string]*SourceState `json:"sources"`
}

// SourceState stores batches keyed by batch ID for a given source ("drive" or "local").
type SourceState struct {
	Batches map[string]*BatchState `json:"batches"`
}

// BatchState stores status and chunk checkpoints for a single Takeout export batch.
type BatchState struct {
	Status      string                 `json:"status"`
	StartedAt   string                 `json:"started_at,omitempty"`
	CompletedAt string                 `json:"completed_at,omitempty"`
	Chunks      map[string]*ChunkState `json:"chunks"`
}

// ChunkState stores resume progress and identity for a single archive chunk.
type ChunkState struct {
	Path             string `json:"path"`
	Size             int64  `json:"size"`
	ModTime          string `json:"mod_time,omitempty"`
	Digest           string `json:"digest,omitempty"`
	Status           string `json:"status"`
	EntriesCommitted int64  `json:"entries_committed"`
	AssetsImported   int64  `json:"assets_imported"`
	CompletedAt      string `json:"completed_at,omitempty"`
}

// LoadCheckpoint reads checkpoint.json or returns an initialized v1 checkpoint if absent.
func LoadCheckpoint(filePath string) (*Checkpoint, error) {
	data, err := os.ReadFile(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return NewCheckpoint(), nil
		}
		return nil, fmt.Errorf("read checkpoint %s: %w", filePath, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return NewCheckpoint(), nil
	}
	var cp Checkpoint
	if err := json.Unmarshal(data, &cp); err != nil {
		return nil, fmt.Errorf("parse checkpoint %s: %w", filePath, err)
	}
	if cp.Version == 0 {
		cp.Version = CheckpointVersion
	}
	if cp.Version != CheckpointVersion {
		return nil, fmt.Errorf("unsupported checkpoint version %d", cp.Version)
	}
	if cp.Sources == nil {
		cp.Sources = make(map[string]*SourceState)
	}
	for _, src := range cp.Sources {
		if src == nil {
			continue
		}
		if src.Batches == nil {
			src.Batches = make(map[string]*BatchState)
		}
		for _, b := range src.Batches {
			if b != nil && b.Chunks == nil {
				b.Chunks = make(map[string]*ChunkState)
			}
		}
	}
	return &cp, nil
}

// NewCheckpoint creates an empty versioned checkpoint.
func NewCheckpoint() *Checkpoint {
	return &Checkpoint{
		Version: CheckpointVersion,
		Sources: make(map[string]*SourceState),
	}
}

// SaveCheckpoint writes checkpoint.json atomically via temp file + Sync + Rename.
func SaveCheckpoint(filePath string, cp *Checkpoint) error {
	if cp == nil {
		return errors.New("checkpoint is nil")
	}
	if cp.Version == 0 {
		cp.Version = CheckpointVersion
	}
	if err := os.MkdirAll(filepath.Dir(filePath), 0o775); err != nil {
		return fmt.Errorf("create checkpoint dir: %w", err)
	}
	data, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal checkpoint: %w", err)
	}
	data = append(data, '\n')
	return writeAtomic(filePath, data, 0o664)
}

// EnsureBatch returns or initializes the BatchState for (source, batchID).
func (cp *Checkpoint) EnsureBatch(source, batchID, startedAt string) *BatchState {
	if cp.Sources == nil {
		cp.Sources = make(map[string]*SourceState)
	}
	src := cp.Sources[source]
	if src == nil {
		src = &SourceState{Batches: make(map[string]*BatchState)}
		cp.Sources[source] = src
	}
	if src.Batches == nil {
		src.Batches = make(map[string]*BatchState)
	}
	b := src.Batches[batchID]
	if b == nil {
		b = &BatchState{
			Status:    "in_progress",
			StartedAt: startedAt,
			Chunks:    make(map[string]*ChunkState),
		}
		src.Batches[batchID] = b
	}
	if b.Chunks == nil {
		b.Chunks = make(map[string]*ChunkState)
	}
	if b.StartedAt == "" {
		b.StartedAt = startedAt
	}
	return b
}

// GetBatch returns an existing BatchState or nil.
func (cp *Checkpoint) GetBatch(source, batchID string) *BatchState {
	if cp == nil || cp.Sources == nil {
		return nil
	}
	src := cp.Sources[source]
	if src == nil || src.Batches == nil {
		return nil
	}
	return src.Batches[batchID]
}

// DeriveBatchID extracts the Takeout batch prefix from relPath or falls back to directory/"default".
func DeriveBatchID(relPath string) string {
	slashPath := filepath.ToSlash(relPath)
	base := path.Base(slashPath)
	if m := takeoutBatchRe.FindStringSubmatch(base); len(m) == 2 {
		// Normalize "takeout-" prefix to lowercase and T/Z timestamp markers to uppercase.
		return "takeout-" + strings.ToUpper(m[1][len("takeout-"):])
	}
	dir := path.Dir(slashPath)
	if dir != "" && dir != "." && dir != "/" {
		return strings.TrimPrefix(dir, "/")
	}
	return "default"
}

// IdentityMatches checks whether a checkpointed chunk still matches the remote/local archive metadata.
func IdentityMatches(cs *ChunkState, size int64, modTime, digest string) bool {
	if cs == nil || cs.Size != size {
		return false
	}
	if cs.Digest != "" && digest != "" {
		return cs.Digest == digest
	}
	if cs.ModTime != "" && modTime != "" {
		return cs.ModTime == modTime
	}
	return true
}

// IsChunkCompleted reports whether the chunk was completed with matching identity.
func IsChunkCompleted(cs *ChunkState, size int64, modTime, digest string) bool {
	return cs != nil && cs.Status == "completed" && IdentityMatches(cs, size, modTime, digest)
}

func writeAtomic(target string, data []byte, perm os.FileMode) error {
	tmp := target + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return fmt.Errorf("open temp file %s: %w", tmp, err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("write temp file %s: %w", tmp, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("sync temp file %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("close temp file %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename %s -> %s: %w", tmp, target, err)
	}
	return nil
}
