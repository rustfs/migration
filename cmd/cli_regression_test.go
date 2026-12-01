package cmd

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rustfs/migration/internal/fakes3"
	"github.com/rustfs/migration/internal/store"
)

func TestMain(m *testing.M) {
	for _, key := range []string{
		"OLD_ENDPOINT", "OLD_AK", "OLD_SK", "OLD_REGION", "OLD_SESSION_TOKEN",
		"NEW_ENDPOINT", "NEW_AK", "NEW_SK", "NEW_REGION", "NEW_SESSION_TOKEN",
		"REGION", "BUCKET", "DB_PATH", "CONFLICT_LOG", "SPOOL_DIR",
		"WORKERS", "MULTIPART_CONCURRENCY", "RATE_LIMIT",
		"LIST_MAX_KEYS", "RESPONSE_HEADER_TIMEOUT", "MAX_ATTEMPTS", "AWS_MAX_ATTEMPTS",
		"AWS_CA_BUNDLE", "AWS_PROFILE", "AWS_CONFIG_FILE", "AWS_SHARED_CREDENTIALS_FILE",
		"SOURCE_FROZEN",
	} {
		_ = os.Unsetenv(key)
	}
	os.Exit(m.Run())
}

// TestCLIRunMigrateDiffWorkers drives the real cobra commands against the
// in-process S3 stand-in. YAML asks for one worker; the flags raise it.
// That is the regression for "the flag is what the copy and diff pools use",
// plus the never-overwrite / never-delete invariants.
func TestCLIRunMigrateDiffWorkers(t *testing.T) {
	lm := time.Date(2026, 5, 24, 10, 0, 0, 0, time.UTC)
	oldS3 := fakes3.NewWithObjects(t, "photos", map[string][]byte{
		"a.txt":        []byte("alpha"),
		"b.txt":        []byte("bravo"),
		"c.txt":        []byte("charlie"),
		"d.txt":        []byte("delta"),
		"e.txt":        []byte("echo"),
		"f.txt":        []byte("foxtrot"),
		"conflict.txt": []byte("source-body"),
	}, lm)
	defer oldS3.Close()
	oldS3.SetGetDelay(40 * time.Millisecond)

	newS3 := fakes3.NewWithObjects(t, "photos", map[string][]byte{
		"conflict.txt": []byte("target-must-stay"),
	}, lm.Add(time.Hour))
	defer newS3.Close()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "migration.db")
	conflictPath := filepath.Join(dir, "conflict.log")
	cfgPath := filepath.Join(dir, "config.yaml")
	writeClusterConfig(t, cfgPath, oldS3.URL, newS3.URL, dbPath, conflictPath, dir, `
bucket: photos
workers: 1
multipart_concurrency: 1
multipart_threshold: 1048576
`)

	out, err := execRoot(t, "run", "-c", cfgPath, "--workers", "4")
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	got := oldS3.MaxGetInFlight()
	if got < 2 || got > 4 {
		t.Fatalf("--workers 4 should cap and overlap GETs, max in flight=%d", got)
	}
	for _, key := range []string{"a.txt", "b.txt", "c.txt", "d.txt", "e.txt", "f.txt"} {
		body, ok := newS3.Object("photos", key)
		if !ok {
			t.Fatalf("missing copied object %s", key)
		}
		src, _ := oldS3.Object("photos", key)
		if !bytes.Equal(body, src) {
			t.Fatalf("%s mismatch: got %q", key, body)
		}
	}
	kept, ok := newS3.Object("photos", "conflict.txt")
	if !ok || !bytes.Equal(kept, []byte("target-must-stay")) {
		t.Fatalf("conflict object was overwritten: ok=%v body=%q", ok, kept)
	}
	assertNoUnsafeCalls(t, oldS3, newS3)
	conflictLog, err := os.ReadFile(conflictPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(conflictLog), "conflict.txt") {
		t.Fatalf("conflict log: %q", conflictLog)
	}
	if calls := newS3.PutObjectCalls("a.txt"); calls != 1 {
		t.Fatalf("a.txt put calls after run=%d", calls)
	}
	if calls := newS3.PutObjectCalls("conflict.txt"); calls != 0 {
		t.Fatalf("conflict.txt was written %d times", calls)
	}

	// forEachBucket wraps a per-bucket diff failure as "failed buckets".
	// The report itself is written to stdout before that return.
	diffOut, diffErr := execRootStdout(t, "diff", "-c", cfgPath, "--workers", "4")
	if diffErr == nil || !strings.Contains(diffErr.Error(), "photos") {
		t.Fatalf("diff should fail the bucket, err=%v\n%s", diffErr, diffOut)
	}
	if !strings.Contains(diffOut, "size_mismatch=1") || !strings.Contains(diffOut, "conflict.txt") {
		t.Fatalf("diff report should show the un-overwritten object:\n%s", diffOut)
	}

	oldS3.Put("photos", "g.txt", []byte("golf"), lm, fakes3.Metadata{})
	if out, err := execRoot(t, "scan", "-c", cfgPath); err != nil {
		t.Fatalf("scan: %v\n%s", err, out)
	}
	if out, err := execRoot(t, "migrate", "-c", cfgPath, "--workers", "3"); err != nil {
		t.Fatalf("migrate: %v\n%s", err, out)
	}
	body, ok := newS3.Object("photos", "g.txt")
	if !ok || !bytes.Equal(body, []byte("golf")) {
		t.Fatalf("migrate missed new object: ok=%v body=%q", ok, body)
	}
	kept, _ = newS3.Object("photos", "conflict.txt")
	if !bytes.Equal(kept, []byte("target-must-stay")) {
		t.Fatalf("migrate overwrote conflict: %q", kept)
	}
	if calls := newS3.PutObjectCalls("a.txt"); calls != 1 {
		t.Fatalf("migrate recopied a done object, put calls=%d", calls)
	}
	assertNoUnsafeCalls(t, oldS3, newS3)

	st, err := store.Open(dbPath, "photos")
	if err != nil {
		t.Fatal(err)
	}
	counts, err := st.Counts()
	_ = st.Close()
	if err != nil {
		t.Fatal(err)
	}
	if counts.Total != 8 || counts.Done != 7 || counts.Conflict != 1 || counts.Failed != 0 {
		t.Fatalf("counts after migrate: %+v", counts)
	}

	// status prints to the process stdout, so only the exit status is asserted here.
	// The counters above are the durable check that concurrent writes stayed consistent.
	if _, err := execRoot(t, "status", "-c", cfgPath); err != nil {
		t.Fatalf("status: %v", err)
	}
}

func TestCLIMigrateMultipartAndCleanDiff(t *testing.T) {
	lm := time.Date(2026, 5, 24, 10, 0, 0, 0, time.UTC)
	// Part size must stay at the 5 MiB floor. Two parts (5 MiB + a short tail)
	// still overlap under --multipart-concurrency 2.
	const partSize = 5 * 1024 * 1024
	payload := bytes.Repeat([]byte("z"), partSize+32)
	oldS3 := fakes3.NewWithObjects(t, "photos", map[string][]byte{
		"large.bin": payload,
		"small.txt": []byte("ok"),
	}, lm)
	defer oldS3.Close()
	newS3 := fakes3.New(t)
	defer newS3.Close()
	var started atomic.Int32
	both := make(chan struct{})
	barrier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut && r.URL.Query().Get("partNumber") != "" {
			if started.Add(1) == 2 {
				close(both)
			}
			select {
			case <-both:
			case <-time.After(10 * time.Second):
				http.Error(w, "parts did not overlap", http.StatusRequestTimeout)
				return
			case <-r.Context().Done():
				return
			}
		}
		newS3.Config.Handler.ServeHTTP(w, r)
	}))
	defer barrier.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	writeClusterConfig(t, cfgPath, oldS3.URL, barrier.URL, filepath.Join(dir, "migration.db"), filepath.Join(dir, "conflict.log"), dir, `
bucket: photos
workers: 1
multipart_concurrency: 1
multipart_threshold: 5242880
multipart_part_size: 5242880
`)

	if out, err := execRoot(t, "scan", "-c", cfgPath); err != nil {
		t.Fatalf("scan: %v\n%s", err, out)
	}
	out, err := execRoot(t, "migrate", "-c", cfgPath, "--workers", "2", "--multipart-concurrency", "2")
	if err != nil {
		t.Fatalf("migrate: %v\n%s", err, out)
	}
	if got := started.Load(); got != 2 {
		t.Fatalf("--multipart-concurrency 2 must reach two concurrent uploads, got=%d", got)
	}
	body, ok := newS3.Object("photos", "large.bin")
	if !ok || !bytes.Equal(body, payload) {
		t.Fatalf("large object: ok=%v len=%d", ok, len(body))
	}
	small, ok := newS3.Object("photos", "small.txt")
	if !ok || !bytes.Equal(small, []byte("ok")) {
		t.Fatalf("small object: ok=%v body=%q", ok, small)
	}
	assertNoUnsafeCalls(t, oldS3, newS3)

	diffOut, err := execRoot(t, "diff", "-c", cfgPath, "--workers", "2")
	if err != nil {
		t.Fatalf("diff: %v\n%s", err, diffOut)
	}
	assertNoUnsafeCalls(t, oldS3, newS3)
}

func writeClusterConfig(t *testing.T, path, oldURL, newURL, dbPath, conflictPath, spool, extra string) {
	t.Helper()
	body := "source_frozen: true\n" + "old: {endpoint: " + quote(oldURL) + ", access_key: a, secret_key: b}\n" +
		"new: {endpoint: " + quote(newURL) + ", access_key: c, secret_key: d}\n" +
		"db_path: " + quote(dbPath) + "\n" +
		"conflict_log: " + quote(conflictPath) + "\n" +
		"spool_dir: " + quote(spool) + "\n" +
		extra
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func quote(s string) string {
	return `"` + s + `"`
}

func execRoot(t *testing.T, args ...string) (string, error) {
	t.Helper()
	root := NewRoot()
	buf := new(bytes.Buffer)
	root.SetOut(buf)
	root.SetErr(buf)
	root.SetArgs(args)
	err := root.Execute()
	return buf.String(), err
}

// execRootStdout captures process stdout. diff writes its report there,
// not through cobra's command output.
func execRootStdout(t *testing.T, args ...string) (string, error) {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	_, cmdErr := execRoot(t, args...)
	_ = w.Close()
	os.Stdout = orig
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	_ = r.Close()
	return buf.String(), cmdErr
}

func assertNoUnsafeCalls(t *testing.T, oldS3, newS3 *fakes3.Server) {
	t.Helper()
	if oldS3.DeleteObjectCalls() != 0 || newS3.DeleteObjectCalls() != 0 || oldS3.CopyObjectCalls() != 0 || newS3.CopyObjectCalls() != 0 {
		t.Fatalf("unsafe API calls: oldDelete=%d newDelete=%d oldCopy=%d newCopy=%d",
			oldS3.DeleteObjectCalls(), newS3.DeleteObjectCalls(), oldS3.CopyObjectCalls(), newS3.CopyObjectCalls())
	}
}

func TestDiffCLIExportsIssuesJSONLWithoutOverwriting(t *testing.T) {
	src := fakes3.NewWithObjects(t, "photos", map[string][]byte{"missing\nkey": []byte("source")}, time.Now())
	defer src.Close()
	dst := fakes3.NewWithObjects(t, "photos", map[string][]byte{"extra": []byte("target")}, time.Now())
	defer dst.Close()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	writeClusterConfig(t, cfg, src.URL, dst.URL, filepath.Join(dir, "db"), filepath.Join(dir, "conflicts"), dir, "\nbucket: photos\nworkers: 2\nmultipart_concurrency: 1\n")
	output := filepath.Join(dir, "issues.jsonl")
	_, err := execRootStdout(t, "diff", "-c", cfg, "--extra", "--issues-jsonl", output)
	if err == nil {
		t.Fatal("missing key must fail diff")
	}
	data, err := os.ReadFile(output)
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	entries := map[string]string{}
	for decoder.More() {
		var entry struct{ Bucket, Key, Kind string }
		if err := decoder.Decode(&entry); err != nil {
			t.Fatal(err)
		}
		if entry.Bucket != "photos" {
			t.Fatalf("bucket: %+v", entry)
		}
		entries[entry.Key] = entry.Kind
	}
	if len(entries) != 2 || entries["missing\nkey"] != "missing" || entries["extra"] != "extra" {
		t.Fatalf("entries=%v", entries)
	}
	_, err = execRootStdout(t, "diff", "-c", cfg, "--issues-jsonl", output)
	if err == nil || !strings.Contains(err.Error(), "create diff JSONL") {
		t.Fatalf("existing report accepted: %v", err)
	}
	after, err := os.ReadFile(output)
	if err != nil || !bytes.Equal(data, after) {
		t.Fatalf("report overwritten: %v", err)
	}
}

func TestCLIScanRunAndDiffPaginateAndRecoverFromSlowListing(t *testing.T) {
	lm := time.Date(2026, 12, 1, 2, 45, 0, 0, time.UTC)
	oldBackend := fakes3.New(t)
	defer oldBackend.Close()
	for _, bkt := range []string{"dossier", "thunisoft", "writ"} {
		for i := 0; i < 5; i++ {
			key := "11/方案/" + bkt + "-" + string(rune('a'+i)) + ".docx"
			oldBackend.Put(bkt, key, []byte(bkt+"-"+key), lm, fakes3.Metadata{ContentType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document"})
		}
	}

	var listCalls atomic.Int32
	var stallWritPage2 atomic.Int32
	var badMaxKeys atomic.Bool
	oldSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
			listCalls.Add(1)
			if r.URL.Query().Get("max-keys") != "2" {
				badMaxKeys.Store(true)
			}
			// On bucket "writ" continuation page, stall the first 2 attempts past
			// the 100ms response-header timeout, then succeed on attempt 3.
			if strings.HasPrefix(r.URL.Path, "/writ") && r.URL.Query().Get("continuation-token") != "" {
				if stallWritPage2.Add(1) <= 2 {
					select {
					case <-time.After(300 * time.Millisecond):
					case <-r.Context().Done():
						return
					}
				}
			}
		}
		oldBackend.Config.Handler.ServeHTTP(w, r)
	}))
	defer oldSrv.Close()

	newS3 := fakes3.New(t)
	defer newS3.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	writeClusterConfig(t, cfgPath, oldSrv.URL, newS3.URL, filepath.Join(dir, "migration.db"), filepath.Join(dir, "conflict.log"), dir, `
workers: 2
multipart_concurrency: 1
`)

	out, err := execRoot(t,
		"run", "-c", cfgPath,
		"--strict",
		"--list-max-keys", "2",
		"--response-header-timeout", "100ms",
		"--max-attempts", "4",
	)
	if err != nil {
		t.Fatalf("run with paginated listing and transient header timeouts failed: %v\n%s", err, out)
	}
	if badMaxKeys.Load() {
		t.Fatal("expected every ListObjectsV2 request to carry max-keys=2")
	}
	if stallWritPage2.Load() < 3 {
		t.Fatalf("expected writ continuation page to retry after header timeout, attempts=%d", stallWritPage2.Load())
	}
	// 3 buckets * 3 pages (2+2+1) + 2 retried stalls = at least 11 list calls.
	if listCalls.Load() < 11 {
		t.Fatalf("expected paginated list calls >= 11, got %d", listCalls.Load())
	}

	diffOut, err := execRootStdout(t,
		"diff", "-c", cfgPath,
		"--strict",
		"--list-max-keys", "2",
	)
	if err != nil {
		t.Fatalf("diff --strict failed: %v\n%s", err, diffOut)
	}
	if got := strings.Count(diffOut, "ok=5"); got != 3 {
		t.Fatalf("expected all 3 buckets to verify ok=5, got %d:\n%s", got, diffOut)
	}
}

func TestCLIDefaultListPageSizeIs100WithoutFlags(t *testing.T) {
	lm := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	oldBackend := fakes3.New(t)
	defer oldBackend.Close()
	for i := 0; i < 250; i++ {
		key := "writ/item-" + string([]byte{
			byte('0' + (i/100)%10),
			byte('0' + (i/10)%10),
			byte('0' + i%10),
		}) + ".docx"
		oldBackend.Put("writ", key, []byte(key), lm, fakes3.Metadata{ContentType: "application/octet-stream"})
	}

	var listPages atomic.Int32
	var badMaxKeys atomic.Bool
	oldSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2" {
			listPages.Add(1)
			if r.URL.Query().Get("max-keys") != "100" {
				badMaxKeys.Store(true)
			}
		}
		oldBackend.Config.Handler.ServeHTTP(w, r)
	}))
	defer oldSrv.Close()

	newS3 := fakes3.New(t)
	defer newS3.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	writeClusterConfig(t, cfgPath, oldSrv.URL, newS3.URL, filepath.Join(dir, "migration.db"), filepath.Join(dir, "conflict.log"), dir, `
bucket: writ
workers: 8
`)

	if out, err := execRoot(t, "run", "-c", cfgPath, "--strict"); err != nil {
		t.Fatalf("default run failed: %v\n%s", err, out)
	}
	if badMaxKeys.Load() {
		t.Fatal("default scan/run did not send max-keys=100 on every ListObjectsV2 request")
	}
	if got := listPages.Load(); got != 3 {
		t.Fatalf("expected 3 pages (100+100+50) for 250 objects during scan, got %d", got)
	}

	listPages.Store(0)
	diffOut, err := execRootStdout(t, "diff", "-c", cfgPath, "--strict")
	if err != nil {
		t.Fatalf("default diff failed: %v\n%s", err, diffOut)
	}
	if badMaxKeys.Load() || listPages.Load() != 3 || !strings.Contains(diffOut, "ok=250") {
		t.Fatalf("default diff unexpected state: badMaxKeys=%v pages=%d\n%s", badMaxKeys.Load(), listPages.Load(), diffOut)
	}
}

func TestCLIMaxAttemptsPrecedenceOverInvalidOrLowerAWSEnv(t *testing.T) {
	lm := time.Date(2026, 12, 1, 4, 0, 0, 0, time.UTC)
	oldBackend := fakes3.NewWithObjects(t, "photos", map[string][]byte{
		"11/方案/合同 1+2%final.docx": []byte("plus-and-percent"),
	}, lm)
	defer oldBackend.Close()

	var listAttempts atomic.Int32
	oldSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/" && r.URL.RawQuery == "max-buckets=1000" {
			if listAttempts.Add(1) <= 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		oldBackend.Config.Handler.ServeHTTP(w, r)
	}))
	defer oldSrv.Close()

	newS3 := fakes3.New(t)
	defer newS3.Close()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	writeClusterConfig(t, cfgPath, oldSrv.URL, newS3.URL, filepath.Join(dir, "migration.db"), filepath.Join(dir, "conflict.log"), dir, "workers: 1\n")

	// Case 1: AWS_MAX_ATTEMPTS=invalid overridden by --max-attempts 4.
	t.Setenv("AWS_MAX_ATTEMPTS", "invalid")
	if out, err := execRootStdout(t, "list", "-c", cfgPath, "--max-attempts", "4"); err != nil || !strings.Contains(out, "photos") {
		t.Fatalf("list with --max-attempts overriding invalid AWS_MAX_ATTEMPTS failed: err=%v out=%q", err, out)
	}
	if os.Getenv("AWS_MAX_ATTEMPTS") != "invalid" {
		t.Fatalf("AWS_MAX_ATTEMPTS env was mutated: %q", os.Getenv("AWS_MAX_ATTEMPTS"))
	}

	// Case 2: AWS_MAX_ATTEMPTS=invalid overridden by MAX_ATTEMPTS=4.
	listAttempts.Store(0)
	t.Setenv("MAX_ATTEMPTS", "4")
	if out, err := execRootStdout(t, "list", "-c", cfgPath); err != nil || !strings.Contains(out, "photos") {
		t.Fatalf("list with MAX_ATTEMPTS overriding invalid AWS_MAX_ATTEMPTS failed: err=%v out=%q", err, out)
	}

	// Case 3: AWS_MAX_ATTEMPTS=1 overridden by --max-attempts 4 (and plus-sign key round-trip).
	listAttempts.Store(0)
	t.Setenv("MAX_ATTEMPTS", "")
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	if out, err := execRoot(t, "run", "-c", cfgPath, "--strict", "--max-attempts", "4"); err != nil {
		t.Fatalf("run --max-attempts 4 failed when AWS_MAX_ATTEMPTS=1: %v\n%s", err, out)
	}
	if got, ok := newS3.Object("photos", "11/方案/合同 1+2%final.docx"); !ok || string(got) != "plus-and-percent" {
		t.Fatalf("plus-sign key was corrupted during listing/copy: ok=%v got=%q", ok, got)
	}
	diffOut, err := execRootStdout(t, "diff", "-c", cfgPath, "--strict", "--max-attempts", "4")
	if err != nil || !strings.Contains(diffOut, "ok=1") {
		t.Fatalf("diff --strict failed for plus-sign key: err=%v\n%s", err, diffOut)
	}
}

func TestCLIScanDoesNotBindUnvalidatedTargetAndDiffSkipsJSONLOnBadCA(t *testing.T) {
	lm := time.Date(2026, 12, 1, 4, 30, 0, 0, time.UTC)
	src := fakes3.NewWithObjects(t, "photos", map[string][]byte{"a.txt": []byte("hello")}, lm)
	defer src.Close()
	dst := fakes3.New(t)
	defer dst.Close()
	otherDst := fakes3.New(t)
	defer otherDst.Close()

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "migration.db")
	conflictPath := filepath.Join(dir, "conflict.log")
	cfgPath := filepath.Join(dir, "config.yaml")

	// Start with template placeholder new.endpoint during source-only scan.
	writeClusterConfig(t, cfgPath, src.URL, "http://haproxy.new.local:9000", dbPath, conflictPath, dir, "bucket: photos\nworkers: 1\n")
	if out, err := execRoot(t, "scan", "-c", cfgPath); err != nil {
		t.Fatalf("source-only scan failed: %v\n%s", err, out)
	}

	// Update config with the real destination before running migrate.
	writeClusterConfig(t, cfgPath, src.URL, dst.URL, dbPath, conflictPath, dir, "bucket: photos\nworkers: 1\n")
	if out, err := execRoot(t, "migrate", "-c", cfgPath, "--strict"); err != nil {
		t.Fatalf("migrate failed after updating placeholder target endpoint: %v\n%s", err, out)
	}

	// Once migrated against dst.URL, running against otherDst.URL must fail BEFORE invalidating scan completeness.
	writeClusterConfig(t, cfgPath, src.URL, otherDst.URL, dbPath, conflictPath, dir, "bucket: photos\nworkers: 1\n")
	if _, err := execRoot(t, "run", "-c", cfgPath); err == nil || !strings.Contains(err.Error(), "photos") {
		t.Fatalf("expected run against mismatched bound target to fail, got: %v", err)
	}
	st, err := store.OpenExisting(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RequireCompleteScan(); err != nil {
		_ = st.Close()
		t.Fatalf("target mismatch during run invalidated prior completed scan: %v", err)
	}
	_ = st.Close()

	// diff --issues-jsonl must not leave a 0-byte JSONL file when AWS_CA_BUNDLE is unreadable.
	writeClusterConfig(t, cfgPath, src.URL, dst.URL, dbPath, conflictPath, dir, "bucket: photos\nworkers: 1\n")
	jsonlPath := filepath.Join(dir, "bad-ca.jsonl")
	t.Setenv("AWS_CA_BUNDLE", filepath.Join(dir, "missing-ca.pem"))
	if _, err := execRoot(t, "diff", "-c", cfgPath, "--issues-jsonl", jsonlPath); err == nil {
		t.Fatal("expected diff with missing AWS_CA_BUNDLE to fail")
	}
	if _, err := os.Stat(jsonlPath); !os.IsNotExist(err) {
		t.Fatalf("failed client init left premature JSONL file: %v", err)
	}
}
