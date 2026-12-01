package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	for _, key := range []string{
		"OLD_ENDPOINT", "OLD_AK", "OLD_SK", "OLD_REGION", "OLD_SESSION_TOKEN",
		"NEW_ENDPOINT", "NEW_AK", "NEW_SK", "NEW_REGION", "NEW_SESSION_TOKEN",
		"REGION", "BUCKET", "DB_PATH", "CONFLICT_LOG", "SPOOL_DIR",
		"WORKERS", "MULTIPART_CONCURRENCY", "RATE_LIMIT",
		"LIST_MAX_KEYS", "RESPONSE_HEADER_TIMEOUT", "MAX_ATTEMPTS", "AWS_MAX_ATTEMPTS",
		"SOURCE_FROZEN",
	} {
		_ = os.Unsetenv(key)
	}
	os.Exit(m.Run())
}

func TestLoadAppliesEnvironmentOverrides(t *testing.T) {
	t.Setenv("OLD_ENDPOINT", "http://old-env:9000")
	t.Setenv("OLD_AK", "old-env-ak")
	t.Setenv("OLD_SK", "old-env-sk")
	t.Setenv("NEW_ENDPOINT", "http://new-env:9000")
	t.Setenv("NEW_AK", "new-env-ak")
	t.Setenv("NEW_SK", "new-env-sk")
	t.Setenv("REGION", "env-region")
	t.Setenv("BUCKET", "env-bucket")
	t.Setenv("DB_PATH", "env.db")
	t.Setenv("CONFLICT_LOG", "env-conflict.log")

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`
old:
  endpoint: "http://old-file:9000"
  access_key: "old-file-ak"
  secret_key: "old-file-sk"
new:
  endpoint: "http://new-file:9000"
  access_key: "new-file-ak"
  secret_key: "new-file-sk"
bucket: "file-bucket"
`), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}

	if cfg.Old.Endpoint != "http://old-env:9000" || cfg.Old.AccessKey != "old-env-ak" || cfg.Old.SecretKey != "old-env-sk" {
		t.Fatalf("old env override failed: %+v", cfg.Old)
	}
	if cfg.New.Endpoint != "http://new-env:9000" || cfg.New.AccessKey != "new-env-ak" || cfg.New.SecretKey != "new-env-sk" {
		t.Fatalf("new env override failed: %+v", cfg.New)
	}
	if cfg.Old.Region != "env-region" || cfg.New.Region != "env-region" {
		t.Fatalf("shared region override failed: old=%q new=%q", cfg.Old.Region, cfg.New.Region)
	}
	if cfg.Bucket != "env-bucket" || cfg.DBPath != "env.db" || cfg.ConflictLog != "env-conflict.log" {
		t.Fatalf("top-level env override failed: bucket=%q db=%q conflict=%q", cfg.Bucket, cfg.DBPath, cfg.ConflictLog)
	}
}

func TestOptionalBucketMeansAll(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`
old:
  endpoint: "http://old:9000/"
  access_key: a
  secret_key: b
new:
  endpoint: "http://new:9000"
  access_key: c
  secret_key: d
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AllBuckets() {
		t.Fatalf("expected all-buckets mode, got %q", cfg.Bucket)
	}
	if cfg.Old.Endpoint != "http://old:9000" {
		t.Fatalf("trailing slash not stripped: %q", cfg.Old.Endpoint)
	}
	if cfg.Workers != 16 || cfg.MultipartThreshold != 50*1024*1024 {
		t.Fatalf("defaults: workers=%d threshold=%d", cfg.Workers, cfg.MultipartThreshold)
	}
	if cfg.DBPathFor("photos") != "migration-photos.db" {
		t.Fatalf("derived db path: %s", cfg.DBPathFor("photos"))
	}
	if cfg.ConflictLogFor("photos") != "conflict-photos.log" {
		t.Fatalf("derived conflict path: %s", cfg.ConflictLogFor("photos"))
	}
}

func TestSingleBucketUsesConfiguredPaths(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`
old: {endpoint: "http://a:1", access_key: a, secret_key: b}
new: {endpoint: "http://b:2", access_key: c, secret_key: d}
bucket: photos
db_path: /state/migration.db
conflict_log: /state/conflict.log
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DBPathFor("photos") != "/state/migration.db" {
		t.Fatalf("got %s", cfg.DBPathFor("photos"))
	}
	if cfg.ConflictLogFor("photos") != "/state/conflict.log" {
		t.Fatalf("got %s", cfg.ConflictLogFor("photos"))
	}
}

func TestRejectsBadBucketName(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`
old: {endpoint: "http://a:1", access_key: a, secret_key: b}
bucket: a/b
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected error")
	}
}

func TestValidateSourceVsPair(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`
old: {endpoint: "http://a:1", access_key: a, secret_key: b}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.ValidateSource(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.ValidatePair(); err == nil {
		t.Fatal("expected pair validation to fail")
	}
}

func TestMultipartPartSizeMinimum(t *testing.T) {
	const base = `
old:
  endpoint: "http://old:9000"
  access_key: a
  secret_key: b
new:
  endpoint: "http://new:9000"
  access_key: c
  secret_key: d
`

	t.Run("default stays 16MiB", func(t *testing.T) {
		for _, body := range []string{base, base + "multipart_part_size: 0\n"} {
			cfg := loadPartSizeYAML(t, body)
			if cfg.MultipartPartSize != 16*1024*1024 {
				t.Fatalf("default part size = %d, want %d", cfg.MultipartPartSize, 16*1024*1024)
			}
		}
	})

	t.Run("explicit value at or above minimum is kept", func(t *testing.T) {
		cfg := loadPartSizeYAML(t, base+"multipart_part_size: 5242880\n")
		if cfg.MultipartPartSize != MinMultipartPartSize {
			t.Fatalf("part size = %d, want %d", cfg.MultipartPartSize, MinMultipartPartSize)
		}
		cfg = loadPartSizeYAML(t, base+"multipart_part_size: 16777216\n")
		if cfg.MultipartPartSize != 16*1024*1024 {
			t.Fatalf("part size = %d, want 16MiB", cfg.MultipartPartSize)
		}
	})

	t.Run("below 5MiB fails load", func(t *testing.T) {
		for _, size := range []int64{1, 1024 * 1024, MinMultipartPartSize - 1} {
			path := filepath.Join(t.TempDir(), "config.yaml")
			body := base + "multipart_part_size: " + strconv.FormatInt(size, 10) + "\n"
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if err == nil {
				t.Fatalf("part size %d: expected error", size)
			}
			msg := err.Error()
			if !strings.Contains(msg, "5242880") || !strings.Contains(msg, "EntityTooSmall") {
				t.Fatalf("part size %d: error %q missing minimum or EntityTooSmall", size, msg)
			}
		}
	})
}

func loadPartSizeYAML(t *testing.T, body string) *Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestApplyBucketFlag(t *testing.T) {
	c := &Config{}
	c.ApplyBucketFlag(" photos ")
	if c.Bucket != "photos" {
		t.Fatalf("got %q", c.Bucket)
	}
}

func TestConcurrencyYAMLAndDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`
old: {endpoint: "http://a:1", access_key: a, secret_key: b}
new: {endpoint: "http://b:2", access_key: c, secret_key: d}
workers: 8
multipart_concurrency: 2
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Workers != 8 || cfg.MultipartConcurrency != 2 {
		t.Fatalf("yaml concurrency lost: workers=%d parts=%d", cfg.Workers, cfg.MultipartConcurrency)
	}
	if cfg.MaxInFlight() != 16 {
		t.Fatalf("max in flight: %d", cfg.MaxInFlight())
	}
}

func TestConcurrencyEnvOverridesYAML(t *testing.T) {
	t.Setenv("WORKERS", "12")
	t.Setenv("MULTIPART_CONCURRENCY", "6")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`
old: {endpoint: "http://a:1", access_key: a, secret_key: b}
workers: 3
multipart_concurrency: 1
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Workers != 12 || cfg.MultipartConcurrency != 6 {
		t.Fatalf("env override failed: workers=%d parts=%d", cfg.Workers, cfg.MultipartConcurrency)
	}
	if err := cfg.ApplyConcurrencyOverrides(9, 3, true, true); err != nil {
		t.Fatal(err)
	}
	if cfg.Workers != 9 || cfg.MultipartConcurrency != 3 {
		t.Fatalf("cli should win: workers=%d parts=%d", cfg.Workers, cfg.MultipartConcurrency)
	}
}

func TestRejectsNonPositiveConcurrency(t *testing.T) {
	cases := []string{
		"workers: -1\n",
		"multipart_concurrency: -2\n",
		"multipart_threshold: -1\n",
		"multipart_part_size: -5\n",
	}
	for _, extra := range cases {
		path := filepath.Join(t.TempDir(), "config.yaml")
		body := "old: {endpoint: \"http://a:1\", access_key: a, secret_key: b}\n" + extra
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil {
			t.Fatalf("expected error for %q", extra)
		}
	}

	t.Setenv("WORKERS", "0")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`
old: {endpoint: "http://a:1", access_key: a, secret_key: b}
workers: 4
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected WORKERS=0 to fail")
	}
}

func TestRejectsBadConcurrencyEnv(t *testing.T) {
	t.Setenv("MULTIPART_CONCURRENCY", "nope")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(`
old: {endpoint: "http://a:1", access_key: a, secret_key: b}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("expected non-integer env to fail")
	}
}

func TestApplyConcurrencyOverridesRejectsZero(t *testing.T) {
	c := &Config{Workers: 4, MultipartConcurrency: 2, MultipartThreshold: 1, MultipartPartSize: 1}
	if err := c.ApplyConcurrencyOverrides(0, 2, true, false); err == nil {
		t.Fatal("expected workers=0 to fail")
	}
	if c.Workers != 4 {
		t.Fatalf("failed override mutated workers to %d", c.Workers)
	}
	if err := c.ApplyConcurrencyOverrides(4, 0, false, true); err == nil {
		t.Fatal("expected multipart 0 to fail")
	}
}

func TestConcurrencyPriorityAndZeroDefaults(t *testing.T) {
	base := "old: {endpoint: \"http://a:1\", access_key: a, secret_key: b}\n"
	cases := []struct {
		name    string
		yaml    string
		envW    string
		envP    string
		wantW   int
		wantP   int
		wantErr string
	}{
		{name: "omit uses defaults", wantW: 16, wantP: 4},
		{name: "yaml zero uses defaults", yaml: "workers: 0\nmultipart_concurrency: 0\n", wantW: 16, wantP: 4},
		{name: "yaml value kept", yaml: "workers: 5\nmultipart_concurrency: 3\n", wantW: 5, wantP: 3},
		{name: "env overrides yaml", yaml: "workers: 5\nmultipart_concurrency: 3\n", envW: "8", envP: "6", wantW: 8, wantP: 6},
		{name: "env workers only", yaml: "workers: 5\nmultipart_concurrency: 3\n", envW: "9", wantW: 9, wantP: 3},
		{name: "negative yaml workers", yaml: "workers: -1\n", wantErr: "workers must be >= 1"},
		{name: "negative yaml multipart", yaml: "multipart_concurrency: -2\n", wantErr: "multipart_concurrency must be >= 1"},
		{name: "env workers zero", yaml: "workers: 5\n", envW: "0", wantErr: "WORKERS must be >= 1"},
		{name: "env multipart zero", envP: "0", wantErr: "MULTIPART_CONCURRENCY must be >= 1"},
		{name: "env workers negative", envW: "-4", wantErr: "WORKERS must be >= 1"},
		{name: "env workers not integer", envW: "many", wantErr: "not an integer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.envW != "" {
				t.Setenv("WORKERS", tc.envW)
			}
			if tc.envP != "" {
				t.Setenv("MULTIPART_CONCURRENCY", tc.envP)
			}
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(base+tc.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Workers != tc.wantW || cfg.MultipartConcurrency != tc.wantP {
				t.Fatalf("workers=%d multipart=%d, want %d and %d", cfg.Workers, cfg.MultipartConcurrency, tc.wantW, tc.wantP)
			}
		})
	}
}

func TestJobBufferCaps(t *testing.T) {
	if JobBuffer(1) != 2 {
		t.Fatalf("got %d", JobBuffer(1))
	}
	if JobBuffer(100000) != 2048 {
		t.Fatalf("got %d", JobBuffer(100000))
	}
}

func TestRejectsUnsafeBucketNamesAndEndpointCredentials(t *testing.T) {
	for _, name := range []string{"../other", `..\..\state`, "line\nbreak", ".", "..", "file?mode=ro"} {
		if err := ValidateBucketName(name); err == nil {
			t.Fatalf("accepted %q", name)
		}
	}
	c := Config{Old: Endpoint{Endpoint: "https://a:private-secret@example.com", AccessKey: "a", SecretKey: "b"}}
	if err := c.ValidateSource(); err == nil || strings.Contains(err.Error(), "private-secret") {
		t.Fatalf("expected safe endpoint error: %v", err)
	}
}

func TestMultipartPartSizeMaximum(t *testing.T) {
	c := Config{MultipartPartSize: MaxMultipartPartSize}
	if err := c.validateMultipartPartSize(); err != nil {
		t.Fatal(err)
	}
	c.MultipartPartSize++
	if err := c.validateMultipartPartSize(); err == nil {
		t.Fatal("part size above 5 GiB accepted")
	}
}

func TestTransportTuningDefaultsEnvAndCLIPrecedence(t *testing.T) {
	const base = "old: {endpoint: \"http://a:1\", access_key: a, secret_key: b}\n"

	t.Run("defaults when omitted or zero", func(t *testing.T) {
		for _, yamlBody := range []string{
			base,
			base + "list_max_keys: 0\nresponse_header_timeout: 0\nmax_attempts: 0\n",
			base + "response_header_timeout: 0s\n",
		} {
			cfg := loadPartSizeYAML(t, yamlBody)
			if cfg.ListMaxKeys != DefaultListMaxKeys {
				t.Fatalf("ListMaxKeys = %d, want %d", cfg.ListMaxKeys, DefaultListMaxKeys)
			}
			if cfg.ResponseHeaderTimeout.Duration() != DefaultResponseHeaderTimeout {
				t.Fatalf("ResponseHeaderTimeout = %s, want %s", cfg.ResponseHeaderTimeout, DefaultResponseHeaderTimeout)
			}
			if cfg.MaxAttempts != DefaultMaxAttempts {
				t.Fatalf("MaxAttempts = %d, want %d", cfg.MaxAttempts, DefaultMaxAttempts)
			}
		}
	})

	t.Run("yaml env aws_max_attempts and cli precedence", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "config.yaml")
		body := base + "list_max_keys: 250\nresponse_header_timeout: 3m\nmax_attempts: 6\n"
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}

		// Whitespace env vars must preserve YAML.
		t.Setenv("LIST_MAX_KEYS", "   ")
		t.Setenv("RESPONSE_HEADER_TIMEOUT", "\t")
		t.Setenv("MAX_ATTEMPTS", " ")
		t.Setenv("AWS_MAX_ATTEMPTS", "12")
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ListMaxKeys != 250 || cfg.ResponseHeaderTimeout.String() != "3m0s" || cfg.MaxAttempts != 12 {
			t.Fatalf("AWS_MAX_ATTEMPTS fallback or YAML preservation failed: keys=%d timeout=%s attempts=%d",
				cfg.ListMaxKeys, cfg.ResponseHeaderTimeout, cfg.MaxAttempts)
		}

		// Explicit MAX_ATTEMPTS beats AWS_MAX_ATTEMPTS.
		t.Setenv("LIST_MAX_KEYS", "500")
		t.Setenv("RESPONSE_HEADER_TIMEOUT", "4m30s")
		t.Setenv("MAX_ATTEMPTS", "9")
		cfg, err = Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ListMaxKeys != 500 || cfg.ResponseHeaderTimeout.String() != "4m30s" || cfg.MaxAttempts != 9 {
			t.Fatalf("env override failed: keys=%d timeout=%s attempts=%d",
				cfg.ListMaxKeys, cfg.ResponseHeaderTimeout, cfg.MaxAttempts)
		}

		// CLI overrides beat env and YAML.
		if err := cfg.ApplyTransportOverrides(100, true, "5m", true, 15, true); err != nil {
			t.Fatal(err)
		}
		if cfg.ListMaxKeys != 100 || cfg.ResponseHeaderTimeout.String() != "5m0s" || cfg.MaxAttempts != 15 {
			t.Fatalf("CLI override failed: keys=%d timeout=%s attempts=%d",
				cfg.ListMaxKeys, cfg.ResponseHeaderTimeout, cfg.MaxAttempts)
		}
	})

	t.Run("rejects invalid values", func(t *testing.T) {
		badYAML := []string{
			"list_max_keys: -1\n",
			"list_max_keys: 1001\n",
			"response_header_timeout: -5s\n",
			"response_header_timeout: 2h\n",
			"response_header_timeout: 120\n",
			"max_attempts: -1\n",
			"max_attempts: 101\n",
		}
		for _, extra := range badYAML {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(base+extra), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); err == nil {
				t.Fatalf("expected error for YAML %q", extra)
			}
		}

		cfg := loadPartSizeYAML(t, base)
		if err := cfg.ApplyTransportOverrides(0, true, "", false, 0, false); err == nil {
			t.Fatal("expected CLI list_max_keys=0 to fail")
		}
		if err := cfg.ApplyTransportOverrides(0, false, "0s", true, 0, false); err == nil {
			t.Fatal("expected CLI response_header_timeout=0s to fail")
		}
		if err := cfg.ApplyTransportOverrides(0, false, "", false, 0, true); err == nil {
			t.Fatal("expected CLI max_attempts=0 to fail")
		}
	})

	t.Run("config.example.yaml parses cleanly", func(t *testing.T) {
		cfg, err := Load(filepath.Join("..", "..", "config.example.yaml"))
		if err != nil {
			t.Fatalf("config.example.yaml failed to load: %v", err)
		}
		if cfg.ListMaxKeys != DefaultListMaxKeys || cfg.ResponseHeaderTimeout.Duration() != DefaultResponseHeaderTimeout || cfg.MaxAttempts != DefaultMaxAttempts {
			t.Fatalf("unexpected defaults in config.example.yaml: %+v", cfg)
		}
	})
}
