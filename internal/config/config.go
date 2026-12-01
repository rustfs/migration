package config

import (
	"bytes"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
)

const (
	// DefaultWorkers is the object-level pool size used by run/migrate/diff
	// when YAML omits workers (or sets 0).
	DefaultWorkers = 16
	// DefaultMultipartConcurrency is the per-object part parallelism when
	// multipart_concurrency is omitted or 0.
	DefaultMultipartConcurrency = 4
	// DefaultSpoolMaxBytes bounds temporary copy data for one migration.
	DefaultSpoolMaxBytes int64 = 1 << 30
	// DefaultListMaxKeys bounds each ListObjectsV2 page to 100 keys so HDD-backed
	// S3-compatible clusters return pages quickly without header timeouts.
	DefaultListMaxKeys = 100
	MaxListMaxKeys     = 1000
	// DefaultResponseHeaderTimeout bounds how long the HTTP transport waits
	// for response headers on slow listings or multipart commits.
	DefaultResponseHeaderTimeout = 60 * time.Second
	MaxResponseHeaderTimeout     = time.Hour
	// DefaultMaxAttempts is the per-request S3 attempt budget (1 initial + 4 retries).
	DefaultMaxAttempts = 5
	MaxMaxAttempts     = 100
)

type Endpoint struct {
	Endpoint     string `yaml:"endpoint"`
	AccessKey    string `yaml:"access_key"`
	SecretKey    string `yaml:"secret_key"`
	Region       string `yaml:"region"`
	SessionToken string `yaml:"session_token"`
}

type Config struct {
	Old Endpoint `yaml:"old"`
	New Endpoint `yaml:"new"`

	// Bucket is optional. Empty means "every bucket on the source".
	Bucket        string `yaml:"bucket"`
	DBPath        string `yaml:"db_path"`
	ConflictLog   string `yaml:"conflict_log"`
	SpoolDir      string `yaml:"spool_dir"`
	SpoolMaxBytes int64  `yaml:"spool_max_bytes"`
	// SourceFrozen is an operator assertion, not a remote locking mechanism.
	// Source writes and deletes must remain frozen through final verification.
	SourceFrozen bool `yaml:"source_frozen"`

	Workers              int   `yaml:"workers"`
	MultipartThreshold   int64 `yaml:"multipart_threshold"`
	MultipartPartSize    int64 `yaml:"multipart_part_size"`
	MultipartConcurrency int   `yaml:"multipart_concurrency"`

	// RateLimit is the aggregate source-read cap in bytes per second, shared
	// by every copy worker (including multipart parts). 0 means unlimited.
	// YAML 0 and a missing field both stay unlimited; this is not rewritten
	// to a default the way workers is.
	RateLimit ByteRate `yaml:"rate_limit"`

	// ListMaxKeys caps each ListObjectsV2 page (1..1000; 0 or omitted = 100).
	ListMaxKeys int `yaml:"list_max_keys"`
	// ResponseHeaderTimeout bounds waiting for HTTP response headers on slow
	// listings or multipart commits (0 or omitted = 60s).
	ResponseHeaderTimeout Duration `yaml:"response_header_timeout"`
	// MaxAttempts is the per-request S3 attempt budget (1..100; 0 or omitted = 5).
	MaxAttempts int `yaml:"max_attempts"`
}

// MinMultipartPartSize is the S3 minimum for every part except the last
// (5 MiB). RustFS and other S3-compatible targets reject a smaller non-final
// part with EntityTooSmall.
//
// An undersized value fails at config load instead of being clamped. Other
// knobs are filled in only when unset; none of them are rewritten. The
// per-object adjustment that keeps an upload under 10 000 parts only grows
// an already-valid part size, so it is not a reason to silently raise a
// value the operator chose.
const MinMultipartPartSize int64 = 5 * 1024 * 1024
const MaxMultipartPartSize int64 = 5 * 1024 * 1024 * 1024

type CLIReadOptions struct {
	SkipWorkersEnv               bool
	SkipMultipartConcurrencyEnv  bool
	SkipRateLimitEnv             bool
	SkipSourceFrozenEnv          bool
	SkipListMaxKeysEnv           bool
	SkipResponseHeaderTimeoutEnv bool
	SkipMaxAttemptsEnv           bool
}

// Load parses YAML, applies env overrides and defaults. It does not require
// every field: each command validates what it needs.
func Load(path string) (*Config, error) {
	c, err := LoadForCLI(path, CLIReadOptions{})
	if err != nil {
		return nil, err
	}
	if err := c.ValidateNames(); err != nil {
		return nil, err
	}
	if err := c.ValidateConcurrency(); err != nil {
		return nil, err
	}
	if err := c.validateMultipartPartSize(); err != nil {
		return nil, err
	}
	if err := c.ValidateRateLimit(); err != nil {
		return nil, err
	}
	if err := c.ValidateTransport(); err != nil {
		return nil, err
	}
	return c, nil
}

// LoadForCLI parses YAML, applies env overrides (skipping any env vars whose
// corresponding CLI flag was explicitly set) and defaults, and validates fields
// that cannot be overridden by CLI flags. Callers must apply CLI overrides and
// then validate names, concurrency and rate limit.
func LoadForCLI(path string, opt CLIReadOptions) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: copy config.example.yaml first: %w", path, err)
	}
	c := &Config{}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("config must contain exactly one YAML document")
	}
	if err := c.applyEnvWithOptions(opt); err != nil {
		return nil, err
	}
	c.normalize()
	c.applyDefaults()
	c.normalize()
	if err := c.validateMultipartPartSize(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Config) applyEnvWithOptions(opt CLIReadOptions) error {
	c.Old.Endpoint = envOr(c.Old.Endpoint, "OLD_ENDPOINT")
	c.Old.AccessKey = envOr(c.Old.AccessKey, "OLD_AK")
	c.Old.SecretKey = envOr(c.Old.SecretKey, "OLD_SK")
	c.Old.Region = envOr(c.Old.Region, "OLD_REGION")
	c.Old.SessionToken = envOr(c.Old.SessionToken, "OLD_SESSION_TOKEN")
	c.New.Endpoint = envOr(c.New.Endpoint, "NEW_ENDPOINT")
	c.New.AccessKey = envOr(c.New.AccessKey, "NEW_AK")
	c.New.SecretKey = envOr(c.New.SecretKey, "NEW_SK")
	c.New.Region = envOr(c.New.Region, "NEW_REGION")
	c.New.SessionToken = envOr(c.New.SessionToken, "NEW_SESSION_TOKEN")
	if !opt.SkipSourceFrozenEnv {
		if raw, set := os.LookupEnv("SOURCE_FROZEN"); set {
			v, err := strconv.ParseBool(strings.TrimSpace(raw))
			if err != nil {
				return fmt.Errorf("SOURCE_FROZEN must be true or false")
			}
			c.SourceFrozen = v
		}
	}
	sharedRegion := strings.TrimSpace(os.Getenv("REGION"))
	if sharedRegion != "" {
		if strings.TrimSpace(c.Old.Region) == "" {
			c.Old.Region = sharedRegion
		}
		if strings.TrimSpace(c.New.Region) == "" {
			c.New.Region = sharedRegion
		}
	}
	c.Bucket = envOr(c.Bucket, "BUCKET")
	c.DBPath = envOr(c.DBPath, "DB_PATH")
	c.ConflictLog = envOr(c.ConflictLog, "CONFLICT_LOG")
	c.SpoolDir = envOr(c.SpoolDir, "SPOOL_DIR")
	if !opt.SkipWorkersEnv {
		if err := applyPositiveIntEnv(&c.Workers, "WORKERS"); err != nil {
			return err
		}
	}
	if !opt.SkipMultipartConcurrencyEnv {
		if err := applyPositiveIntEnv(&c.MultipartConcurrency, "MULTIPART_CONCURRENCY"); err != nil {
			return err
		}
	}
	if !opt.SkipRateLimitEnv {
		if err := applyByteRateEnv(&c.RateLimit, "RATE_LIMIT"); err != nil {
			return err
		}
	}
	if !opt.SkipListMaxKeysEnv {
		if err := applyBoundedIntEnv(&c.ListMaxKeys, "LIST_MAX_KEYS", 1, MaxListMaxKeys); err != nil {
			return err
		}
	}
	if !opt.SkipResponseHeaderTimeoutEnv {
		if err := applyPositiveDurationEnv(&c.ResponseHeaderTimeout, "RESPONSE_HEADER_TIMEOUT"); err != nil {
			return err
		}
	}
	if !opt.SkipMaxAttemptsEnv {
		if strings.TrimSpace(os.Getenv("MAX_ATTEMPTS")) != "" {
			if err := applyBoundedIntEnv(&c.MaxAttempts, "MAX_ATTEMPTS", 1, MaxMaxAttempts); err != nil {
				return err
			}
		} else if err := applyBoundedIntEnv(&c.MaxAttempts, "AWS_MAX_ATTEMPTS", 1, MaxMaxAttempts); err != nil {
			return err
		}
	}
	return nil
}

// applyPositiveIntEnv overrides dst when key is set. Empty means "leave YAML".
// Zero and negative values are rejected so an explicit env typo cannot fall
// through to the default.
func applyPositiveIntEnv(dst *int, key string) error {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fmt.Errorf("env %s=%q is not an integer", key, raw)
	}
	if n < 1 {
		return fmt.Errorf("env %s must be >= 1, got %d", key, n)
	}
	*dst = n
	return nil
}

func applyBoundedIntEnv(dst *int, key string, minVal, maxVal int) error {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return fmt.Errorf("env %s=%q is not an integer", key, raw)
	}
	if n < minVal || n > maxVal {
		return fmt.Errorf("env %s must be between %d and %d, got %d", key, minVal, maxVal, n)
	}
	*dst = n
	return nil
}

func applyPositiveDurationEnv(dst *Duration, key string) error {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil
	}
	d, err := ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("env %s: %w", key, err)
	}
	if d <= 0 || d > MaxResponseHeaderTimeout {
		return fmt.Errorf("env %s must be > 0 and <= %s, got %s", key, MaxResponseHeaderTimeout, d)
	}
	*dst = Duration(d)
	return nil
}

// applyByteRateEnv overrides dst when key is set. Empty means "leave YAML".
// 0 is a real value (unlimited) and replaces a YAML cap. Negative values and
// unknown suffixes are rejected.
func applyByteRateEnv(dst *ByteRate, key string) error {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return nil
	}
	n, err := ParseByteRate(raw)
	if err != nil {
		return fmt.Errorf("env %s: %w", key, err)
	}
	*dst = ByteRate(n)
	return nil
}

func envOr(current, key string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return current
}

func (c *Config) applyDefaults() {
	if c.DBPath == "" {
		c.DBPath = "./migration.db"
	}
	if c.ConflictLog == "" {
		c.ConflictLog = "./conflict.log"
	}
	// 0 (omitted) means "use the default". Negatives are left in place so
	// ValidateConcurrency / ValidateTransport can reject them instead of silently rewriting a typo.
	if c.Workers == 0 {
		c.Workers = DefaultWorkers
	}
	if c.MultipartThreshold == 0 {
		c.MultipartThreshold = 50 * 1024 * 1024
	}
	if c.MultipartPartSize == 0 {
		c.MultipartPartSize = 16 * 1024 * 1024
	}
	if c.MultipartConcurrency == 0 {
		c.MultipartConcurrency = DefaultMultipartConcurrency
	}
	if c.ListMaxKeys == 0 {
		c.ListMaxKeys = DefaultListMaxKeys
	}
	if c.ResponseHeaderTimeout == 0 {
		c.ResponseHeaderTimeout = Duration(DefaultResponseHeaderTimeout)
	}
	if c.MaxAttempts == 0 {
		c.MaxAttempts = DefaultMaxAttempts
	}
	// RateLimit 0 (omitted) stays 0: unlimited. Do not invent a default cap.
	if c.SpoolMaxBytes == 0 {
		c.SpoolMaxBytes = DefaultSpoolMaxBytes
	}
	if c.SpoolDir == "" {
		c.SpoolDir = filepath.Dir(c.DBPath)
	}
	if c.Old.Region == "" {
		c.Old.Region = "us-east-1"
	}
	if c.New.Region == "" {
		c.New.Region = "us-east-1"
	}
}

func (c *Config) normalize() {
	c.Bucket = strings.TrimSpace(c.Bucket)
	c.DBPath = strings.TrimSpace(c.DBPath)
	c.ConflictLog = strings.TrimSpace(c.ConflictLog)
	c.SpoolDir = strings.TrimSpace(c.SpoolDir)
	c.Old.Endpoint = strings.TrimRight(strings.TrimSpace(c.Old.Endpoint), "/")
	c.New.Endpoint = strings.TrimRight(strings.TrimSpace(c.New.Endpoint), "/")
	c.Old.AccessKey = strings.TrimSpace(c.Old.AccessKey)
	c.Old.SecretKey = strings.TrimSpace(c.Old.SecretKey)
	c.Old.SessionToken = strings.TrimSpace(c.Old.SessionToken)
	c.New.AccessKey = strings.TrimSpace(c.New.AccessKey)
	c.New.SecretKey = strings.TrimSpace(c.New.SecretKey)
	c.New.SessionToken = strings.TrimSpace(c.New.SessionToken)
	c.Old.Region = strings.TrimSpace(c.Old.Region)
	c.New.Region = strings.TrimSpace(c.New.Region)
}

func (c *Config) validateMultipartPartSize() error {
	if c.MultipartPartSize < MinMultipartPartSize {
		return fmt.Errorf("multipart_part_size must be >= %d (5 MiB): non-final S3 parts smaller than that are rejected with EntityTooSmall (got %d)", MinMultipartPartSize, c.MultipartPartSize)
	}
	if c.MultipartPartSize > MaxMultipartPartSize {
		return fmt.Errorf("multipart_part_size must be <= 5 GiB")
	}
	return nil
}

func (c *Config) ValidateNames() error {
	if c.Bucket == "" {
		return nil
	}
	return ValidateBucketName(c.Bucket)
}

func ValidateBucketName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\:<>|"?*`) || strings.ContainsFunc(name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return fmt.Errorf("bucket %q must not contain whitespace, control characters or path separators", name)
	}
	return nil
}

// AllBuckets reports whether the operator pinned no bucket (whole instance).
func (c *Config) AllBuckets() bool {
	return c.Bucket == ""
}

// ValidateSource is required by list / scan.
func (c *Config) ValidateSource() error {
	if c.Old.Endpoint == "" {
		return fmt.Errorf("old.endpoint is required")
	}
	if c.Old.AccessKey == "" || c.Old.SecretKey == "" {
		return fmt.Errorf("old.access_key and old.secret_key are required")
	}
	return validateEndpoint(c.Old.Endpoint)
}

// ValidatePair is required by run / migrate / diff.
func (c *Config) ValidatePair() error {
	if err := c.ValidateSource(); err != nil {
		return err
	}
	if c.New.Endpoint == "" {
		return fmt.Errorf("new.endpoint is required")
	}
	if c.New.AccessKey == "" || c.New.SecretKey == "" {
		return fmt.Errorf("new.access_key and new.secret_key are required")
	}
	if err := validateEndpoint(c.New.Endpoint); err != nil {
		return err
	}
	if NormalizeEndpoint(c.Old.Endpoint) == NormalizeEndpoint(c.New.Endpoint) {
		return fmt.Errorf("source and target endpoints must be different")
	}
	return nil
}

// NormalizeEndpoint canonicalizes scheme, host casing, default HTTP/HTTPS ports,
// and trailing slashes so equivalent URLs compare and bind identically.
func NormalizeEndpoint(endpoint string) string {
	endpoint = strings.TrimRight(strings.TrimSpace(endpoint), "/")
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return endpoint
	}
	u.Scheme = strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		u.Host = host + ":" + port
	} else {
		u.Host = host
	}
	u.User = nil
	if u.Path == "/" {
		u.Path = ""
	}
	return strings.TrimRight(u.String(), "/")
}

func validateEndpoint(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("endpoint must be an absolute http or https URL")
	}
	if port := u.Port(); port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return fmt.Errorf("endpoint port %q must be between 1 and 65535", port)
		}
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return fmt.Errorf("endpoint must not contain credentials, a query or a fragment")
	}
	return nil
}

// ValidateMigration validates the conditions for commands that write objects.
func (c *Config) ValidateMigration() error {
	if err := c.ValidatePair(); err != nil {
		return err
	}
	if !c.SourceFrozen {
		return fmt.Errorf("migration requires frozen source writes and deletes; freeze the source, then set source_frozen: true or --source-frozen (this flag does not freeze S3)")
	}
	return nil
}

// ValidateConcurrency checks the knobs that size the worker pool and the
// per-object part semaphore. Call it after defaults and again after CLI overrides.
func (c *Config) ValidateConcurrency() error {
	if c.SpoolMaxBytes < 0 {
		return fmt.Errorf("spool_max_bytes must be positive")
	}
	if c.Workers < 1 {
		return fmt.Errorf("workers must be >= 1, got %d", c.Workers)
	}
	if c.MultipartConcurrency < 1 {
		return fmt.Errorf("multipart_concurrency must be >= 1, got %d", c.MultipartConcurrency)
	}
	if c.Workers > 1024 || c.MultipartConcurrency > 64 || c.Workers > 4096/c.MultipartConcurrency {
		return fmt.Errorf("concurrency exceeds resource limits: workers <= 1024, multipart_concurrency <= 64, product <= 4096")
	}
	if c.MultipartThreshold < 1 {
		return fmt.Errorf("multipart_threshold must be >= 1, got %d", c.MultipartThreshold)
	}
	if c.MultipartPartSize < 1 {
		return fmt.Errorf("multipart_part_size must be >= 1, got %d", c.MultipartPartSize)
	}
	return nil
}

// ApplyConcurrencyOverrides replaces workers and/or multipart concurrency when
// the matching CLI flag was explicitly set. Priority is CLI > env > YAML > default.
func (c *Config) ApplyConcurrencyOverrides(workers, multipart int, workersSet, multipartSet bool) error {
	if workersSet {
		if workers < 1 {
			return fmt.Errorf("workers must be >= 1, got %d", workers)
		}
		c.Workers = workers
	}
	if multipartSet {
		if multipart < 1 {
			return fmt.Errorf("multipart_concurrency must be >= 1, got %d", multipart)
		}
		c.MultipartConcurrency = multipart
	}
	return c.ValidateConcurrency()
}

// ValidateRateLimit rejects a negative cap. Zero is unlimited.
func (c *Config) ValidateRateLimit() error {
	if c.RateLimit < 0 {
		return fmt.Errorf("rate_limit must be >= 0, got %d", int64(c.RateLimit))
	}
	return nil
}

// ApplyRateLimitOverride replaces the aggregate byte cap when --rate-limit
// was explicitly set. Priority is CLI > env > YAML > default (unlimited).
// 0 means unlimited, including on the CLI.
func (c *Config) ApplyRateLimitOverride(raw string, set bool) error {
	if set {
		n, err := ParseByteRate(raw)
		if err != nil {
			return fmt.Errorf("rate_limit: %w", err)
		}
		c.RateLimit = ByteRate(n)
	}
	return c.ValidateRateLimit()
}

// ValidateTransport validates S3 listing page size, HTTP response-header
// timeout, and per-request S3 attempt limits.
func (c *Config) ValidateTransport() error {
	if c.ListMaxKeys < 1 || c.ListMaxKeys > MaxListMaxKeys {
		return fmt.Errorf("list_max_keys must be between 1 and %d, got %d", MaxListMaxKeys, c.ListMaxKeys)
	}
	if c.ResponseHeaderTimeout <= 0 || c.ResponseHeaderTimeout.Duration() > MaxResponseHeaderTimeout {
		return fmt.Errorf("response_header_timeout must be > 0 and <= %s, got %s", MaxResponseHeaderTimeout, c.ResponseHeaderTimeout)
	}
	if c.MaxAttempts < 1 || c.MaxAttempts > MaxMaxAttempts {
		return fmt.Errorf("max_attempts must be between 1 and %d, got %d", MaxMaxAttempts, c.MaxAttempts)
	}
	return nil
}

// ApplyTransportOverrides applies CLI overrides for listing page size,
// response-header timeout, and retry attempts. Priority is CLI > env > YAML > default.
func (c *Config) ApplyTransportOverrides(
	listMaxKeys int, listMaxKeysSet bool,
	headerTimeoutRaw string, headerTimeoutSet bool,
	maxAttempts int, maxAttemptsSet bool,
) error {
	if listMaxKeysSet {
		if listMaxKeys < 1 || listMaxKeys > MaxListMaxKeys {
			return fmt.Errorf("list_max_keys must be between 1 and %d, got %d", MaxListMaxKeys, listMaxKeys)
		}
		c.ListMaxKeys = listMaxKeys
	}
	if headerTimeoutSet {
		d, err := ParseDuration(headerTimeoutRaw)
		if err != nil {
			return fmt.Errorf("response_header_timeout: %w", err)
		}
		if d <= 0 || d > MaxResponseHeaderTimeout {
			return fmt.Errorf("response_header_timeout must be > 0 and <= %s, got %s", MaxResponseHeaderTimeout, d)
		}
		c.ResponseHeaderTimeout = Duration(d)
	}
	if maxAttemptsSet {
		if maxAttempts < 1 || maxAttempts > MaxMaxAttempts {
			return fmt.Errorf("max_attempts must be between 1 and %d, got %d", MaxMaxAttempts, maxAttempts)
		}
		c.MaxAttempts = maxAttempts
	}
	return c.ValidateTransport()
}

// MaxInFlight estimates per-host request fan-out: each worker may have
// MultipartConcurrency parts in flight. It sizes HTTP idle pools and is not a hard cap.
func (c *Config) MaxInFlight() int {
	w := c.Workers
	if w < 1 {
		w = 1
	}
	p := c.MultipartConcurrency
	if p < 1 {
		p = 1
	}
	if w > 100000 || p > 10000 {
		return 1024
	}
	n := w * p
	if n < 1 || n > 1024 {
		return 1024
	}
	return n
}

// JobBuffer bounds the in-memory queue in front of a worker pool.
func JobBuffer(workers int) int {
	if workers < 1 {
		workers = 1
	}
	if workers >= 1024 {
		return 2048
	}
	return workers * 2
}

// ApplyBucketFlag overrides YAML/env when --bucket is passed.
func (c *Config) ApplyBucketFlag(flag string) {
	c.Bucket = strings.TrimSpace(flag)
}

// DBPathFor returns the state DB for one bucket. Single-bucket mode uses
// db_path verbatim; all-buckets mode preserves the configured job basename.
func (c *Config) DBPathFor(bucket string) string {
	if !c.AllBuckets() {
		return c.DBPath
	}
	return bucketPath(c.DBPath, bucket, ".db")
}

// ConflictLogFor follows the same rule as DBPathFor.
func (c *Config) ConflictLogFor(bucket string) string {
	if !c.AllBuckets() {
		return c.ConflictLog
	}
	return bucketPath(c.ConflictLog, bucket, ".log")
}

func bucketPath(base, bucket, fallbackExt string) string {
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(filepath.Base(base), ext)
	if ext == "" {
		ext = fallbackExt
	}
	return sibling(base, stem+"-"+bucket+ext)
}

func sibling(base, name string) string {
	dir := filepath.Dir(base)
	if dir == "" || dir == "." {
		return name
	}
	return filepath.Join(dir, name)
}
