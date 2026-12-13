package config

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
)

const (
	DefaultBatchUploadBytes       int64 = 1 << 30
	DefaultBatchSingleSourceBytes int64 = 1 << 20
	DefaultBatchMaxSources              = 1_000_000
)

// ContestBatchConfig is shared by HTTP intake, archive parsing, and scheduling.
type ContestBatchConfig struct {
	MaxUploadBytes         int64 `yaml:"max_upload_bytes"`
	MultipartOverheadBytes int64 `yaml:"multipart_overhead_bytes"`
	MaxSourceBytes         int64 `yaml:"max_source_bytes"`
	MaxSingleSourceBytes   int64 `yaml:"max_single_source_bytes"`
	MaxSources             int   `yaml:"max_sources"`
	MaxCases               int64 `yaml:"max_cases"`
	ActivePerOwner         int   `yaml:"active_per_owner"`
	ActiveGlobal           int   `yaml:"active_global"`
	QueuedPerOwner         int   `yaml:"queued_per_owner"`
	QueuedGlobal           int   `yaml:"queued_global"`
	MaxArchiveURLs         int   `yaml:"max_archive_urls"`
	MaxManifestGroups      int   `yaml:"max_manifest_groups"`
	MaxManifestBytes       int64 `yaml:"max_manifest_bytes"`
	PreparationWorkers     int   `yaml:"preparation_workers"`
	MaxMetadataBytes       int64 `yaml:"max_metadata_bytes"`
	ActiveProgramLimit     int   `yaml:"active_program_limit"`
}

// DefaultContestBatchConfig returns the default production limits for contest
// batch tests (1 GiB uploads and source budgets).
func DefaultContestBatchConfig() ContestBatchConfig {
	return ContestBatchConfig{
		MaxUploadBytes:         DefaultBatchUploadBytes,
		MultipartOverheadBytes: 16 << 20,
		MaxSourceBytes:         DefaultBatchUploadBytes,
		MaxSingleSourceBytes:   DefaultBatchSingleSourceBytes,
		MaxSources:             DefaultBatchMaxSources,
		MaxCases:               1_000_000_000,
		ActivePerOwner:         10,
		ActiveGlobal:           50,
		QueuedPerOwner:         100,
		QueuedGlobal:           500,
		MaxArchiveURLs:         64,
		MaxManifestGroups:      256,
		MaxManifestBytes:       4 << 20,
		PreparationWorkers:     2,
		MaxMetadataBytes:       64 << 10,
		ActiveProgramLimit:     2000,
	}
}

func (c ContestBatchConfig) MultipartLimitBytes() int64 {
	return c.MaxUploadBytes + c.MultipartOverheadBytes
}

// The reader probes one byte past each limit to detect overflow, including
// when the client or the remote server does not send Content-Length.
func (c ContestBatchConfig) validate() error {
	if c.MaxUploadBytes <= 0 || c.MultipartOverheadBytes <= 0 || c.MaxSourceBytes <= 0 ||
		c.MaxSingleSourceBytes <= 0 || c.MaxSources <= 0 || c.MaxCases <= 0 ||
		c.ActivePerOwner <= 0 || c.ActiveGlobal <= 0 || c.QueuedPerOwner <= 0 || c.QueuedGlobal <= 0 ||
		c.MaxArchiveURLs <= 0 || c.MaxManifestGroups <= 0 || c.MaxManifestBytes <= 0 ||
		c.MaxMetadataBytes <= 0 || c.PreparationWorkers <= 0 || c.ActiveProgramLimit <= 0 {
		return fmt.Errorf("contest_batch limits must be positive integers")
	}
	if c.MaxUploadBytes >= math.MaxInt64-c.MultipartOverheadBytes ||
		c.MaxSingleSourceBytes == math.MaxInt64 || c.MaxMetadataBytes == math.MaxInt64 ||
		c.MaxManifestBytes == math.MaxInt64 || c.MaxSources > (math.MaxInt-1)/3 {
		return fmt.Errorf("contest_batch limits overflow the byte or entry counters")
	}
	return nil
}

func (c *ContestBatchConfig) applyEnv() error {
	if err := batchOverride("CONTEST_BATCH_MAX_UPLOAD_BYTES", &c.MaxUploadBytes); err != nil {
		return err
	}
	if err := batchOverride("CONTEST_BATCH_MULTIPART_OVERHEAD_BYTES", &c.MultipartOverheadBytes); err != nil {
		return err
	}
	if err := batchOverride("CONTEST_BATCH_MAX_SOURCE_BYTES", &c.MaxSourceBytes); err != nil {
		return err
	}
	if err := batchOverride("CONTEST_BATCH_MAX_SINGLE_SOURCE_BYTES", &c.MaxSingleSourceBytes); err != nil {
		return err
	}
	if err := batchOverride("CONTEST_BATCH_MAX_SOURCES", &c.MaxSources); err != nil {
		return err
	}
	if err := batchOverride("CONTEST_BATCH_MAX_CASES", &c.MaxCases); err != nil {
		return err
	}
	if err := batchOverride("CONTEST_BATCH_ACTIVE_PER_OWNER", &c.ActivePerOwner); err != nil {
		return err
	}
	if err := batchOverride("CONTEST_BATCH_ACTIVE_GLOBAL", &c.ActiveGlobal); err != nil {
		return err
	}
	if err := batchOverride("CONTEST_BATCH_QUEUED_PER_OWNER", &c.QueuedPerOwner); err != nil {
		return err
	}
	if err := batchOverride("CONTEST_BATCH_QUEUED_GLOBAL", &c.QueuedGlobal); err != nil {
		return err
	}
	if err := batchOverride("CONTEST_BATCH_MAX_ARCHIVE_URLS", &c.MaxArchiveURLs); err != nil {
		return err
	}
	if err := batchOverride("CONTEST_BATCH_MAX_MANIFEST_GROUPS", &c.MaxManifestGroups); err != nil {
		return err
	}
	if err := batchOverride("CONTEST_BATCH_MAX_MANIFEST_BYTES", &c.MaxManifestBytes); err != nil {
		return err
	}
	if err := batchOverride("CONTEST_BATCH_PREPARATION_WORKERS", &c.PreparationWorkers); err != nil {
		return err
	}
	if err := batchOverride("CONTEST_BATCH_MAX_METADATA_BYTES", &c.MaxMetadataBytes); err != nil {
		return err
	}
	if err := batchOverride("CONTEST_BATCH_ACTIVE_PROGRAM_LIMIT", &c.ActiveProgramLimit); err != nil {
		return err
	}
	return c.validate()
}

func batchOverride[T int | int64](key string, dest *T) error {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 || int64(T(value)) != value {
		return fmt.Errorf("%s must be a positive integer", key)
	}
	*dest = T(value)
	return nil
}
