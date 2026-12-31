package state

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
)

var lastSuccessRe = regexp.MustCompile(`(?m)^gphotos_sync_last_success=([0-9]+)$`)

// Metrics represents the fail-loud metrics contract at /work/state/metrics.
type Metrics struct {
	ExitCode       int
	AssetsImported int64
	LastSuccess    int64
	LastRun        int64
}

// ReadPriorLastSuccess reads gphotos_sync_last_success from metricsPath, returning 0 if missing/unparseable.
func ReadPriorLastSuccess(metricsPath string) int64 {
	data, err := os.ReadFile(metricsPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return 0
		}
		return 0
	}
	m := lastSuccessRe.FindSubmatch(data)
	if len(m) != 2 {
		return 0
	}
	v, err := strconv.ParseInt(string(m[1]), 10, 64)
	if err != nil || v < 0 {
		return 0
	}
	return v
}

// WriteMetrics atomically writes /work/state/metrics.
func WriteMetrics(metricsPath string, m Metrics) error {
	if err := os.MkdirAll(filepath.Dir(metricsPath), 0o775); err != nil {
		return fmt.Errorf("create metrics dir: %w", err)
	}
	content := fmt.Sprintf(
		"gphotos_sync_exit_code=%d\ngphotos_sync_assets_imported=%d\ngphotos_sync_last_success=%d\ngphotos_sync_last_run=%d\n",
		m.ExitCode, m.AssetsImported, m.LastSuccess, m.LastRun,
	)
	return writeAtomic(metricsPath, []byte(content), 0o664)
}
