package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	DefaultImmichServer          = "http://immich-server:2283"
	DefaultRcloneRemote          = "gdrive:Takeout"
	DefaultLocalPath             = "/backfill"
	DefaultWorkDir               = "/work"
	DefaultStageFlushBytes int64 = 4 * 1024 * 1024 * 1024 // 4 GiB
	DefaultStageHardCap    int64 = 7 * 1024 * 1024 * 1024 // 7 GiB
	DefaultConcurrentTasks       = 4
	DefaultImmichAPIKeyFile      = "/run/secrets/immich_api_key"
	DefaultRcloneConfFile        = "/run/secrets/rclone_conf"
)

// Config holds runtime configuration loaded from environment variables and CLI args.
type Config struct {
	Source                string
	ImmichServer          string
	RcloneRemote          string
	LocalPath             string
	DryRun                bool
	KeepStage             bool
	WorkDir               string
	StateDir              string
	CacheDir              string
	StageDir              string
	StageFlushBytes       int64
	StageHardCapBytes     int64
	ImmichConcurrentTasks int
	ImmichAPIKeyFile      string
	RcloneConfFile        string
	ImmichGoBin           string
	RcloneBin             string
}

// Load parses configuration from environment variables and optional source override.
func Load(sourceArg string) (Config, error) {
	workDir := envOrDefault("WORK_DIR", DefaultWorkDir)
	stageDir := envOrDefault("STAGE_DIR", filepath.Join(workDir, "stage"))

	source := strings.TrimSpace(sourceArg)
	if source == "" {
		source = envOrDefault("SYNC_SOURCE", "drive")
	}
	if source != "drive" && source != "local" {
		return Config{}, fmt.Errorf("unknown source %q (want drive|local)", source)
	}

	flushBytes, err := envInt64("STAGE_FLUSH_BYTES", DefaultStageFlushBytes)
	if err != nil {
		return Config{}, fmt.Errorf("invalid STAGE_FLUSH_BYTES: %w", err)
	}
	if flushBytes <= 0 {
		return Config{}, fmt.Errorf("STAGE_FLUSH_BYTES must be positive, got %d", flushBytes)
	}

	hardCapBytes, err := envInt64("STAGE_HARD_CAP_BYTES", DefaultStageHardCap)
	if err != nil {
		return Config{}, fmt.Errorf("invalid STAGE_HARD_CAP_BYTES: %w", err)
	}
	if hardCapBytes <= 0 {
		return Config{}, fmt.Errorf("STAGE_HARD_CAP_BYTES must be positive, got %d", hardCapBytes)
	}

	concurrentTasks, err := envInt("IMMICH_CONCURRENT_TASKS", DefaultConcurrentTasks)
	if err != nil {
		return Config{}, fmt.Errorf("invalid IMMICH_CONCURRENT_TASKS: %w", err)
	}
	if concurrentTasks <= 0 {
		return Config{}, fmt.Errorf("IMMICH_CONCURRENT_TASKS must be positive, got %d", concurrentTasks)
	}

	cfg := Config{
		Source:                source,
		ImmichServer:          envOrDefault("IMMICH_SERVER", DefaultImmichServer),
		RcloneRemote:          envOrDefault("RCLONE_REMOTE", DefaultRcloneRemote),
		LocalPath:             envOrDefault("LOCAL_PATH", DefaultLocalPath),
		DryRun:                envBool("DRY_RUN"),
		KeepStage:             envBool("KEEP_STAGE"),
		WorkDir:               workDir,
		StateDir:              filepath.Join(workDir, "state"),
		CacheDir:              filepath.Join(workDir, ".cache"),
		StageDir:              stageDir,
		StageFlushBytes:       flushBytes,
		StageHardCapBytes:     hardCapBytes,
		ImmichConcurrentTasks: concurrentTasks,
		ImmichAPIKeyFile:      envOrDefault("IMMICH_API_KEY_FILE", DefaultImmichAPIKeyFile),
		RcloneConfFile:        envOrDefault("RCLONE_CONF_FILE", DefaultRcloneConfFile),
		ImmichGoBin:           envOrDefault("IMMICH_GO_BIN", "immich-go"),
		RcloneBin:             envOrDefault("RCLONE_BIN", "rclone"),
	}
	return cfg, nil
}

// EnsureDirs creates StateDir, CacheDir, and StageDir if they do not exist.
func (c Config) EnsureDirs() error {
	for _, dir := range []string{c.StateDir, c.CacheDir, c.StageDir} {
		if err := os.MkdirAll(dir, 0o775); err != nil {
			return fmt.Errorf("create directory %s: %w", dir, err)
		}
	}
	return nil
}

// ReadSecret reads and trims a secret file without exposing its contents in errors.
func ReadSecret(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read secret file %s: %w", path, err)
	}
	val := strings.TrimSpace(string(data))
	if val == "" {
		return "", fmt.Errorf("secret file %s is empty", path)
	}
	return val, nil
}

func envOrDefault(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func envBool(key string) bool {
	v := strings.TrimSpace(os.Getenv(key))
	return v == "1" || strings.EqualFold(v, "true")
}

func envInt64(key string, def int64) (int64, error) {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def, nil
	}
	return strconv.ParseInt(strings.TrimSpace(v), 10, 64)
}

func envInt(key string, def int) (int, error) {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return def, nil
	}
	return strconv.Atoi(strings.TrimSpace(v))
}
