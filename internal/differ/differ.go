package differ

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"sync"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/rustfs/migration/internal/cluster"
	"github.com/rustfs/migration/internal/config"
	"github.com/rustfs/migration/internal/s3client"
	"github.com/rustfs/migration/internal/store"
	_ "modernc.org/sqlite"
)

const maxPrinted = 50

type Issue struct {
	Key    string
	Kind   string // missing | size | content | metadata | extra
	Detail string
}

type Result struct {
	Bucket           string
	OK               int64
	Missing          int64
	SizeMismatch     int64
	ETagMismatch     int64 // Retained for compatibility; ETags alone do not prove different content.
	ContentMismatch  int64
	MetadataMismatch int64
	Extra            int64
	Issues           []Issue
}

func (r Result) HasGaps() bool {
	return r.Missing > 0 || r.SizeMismatch > 0 || r.ETagMismatch > 0 || r.ContentMismatch > 0 || r.MetadataMismatch > 0
}

type Options struct {
	Workers int
	// ListMaxKeys caps each ListObjectsV2 page (1..1000; <= 0 uses default 100).
	ListMaxKeys int
	ReportExtra bool
	// TempDir overrides the directory for the temporary SQLite index used when
	// ReportExtra is true (e.g. spool_dir). Empty uses the OS temp directory.
	TempDir string
	Writer  io.Writer
	// IssuesJSONL receives every issue, one JSON object per line. The caller owns it.
	IssuesJSONL io.Writer
}

type listed struct {
	key  string
	size int64
	etag string
}

// Run compares all current source objects with the target. Equal sizes are
// verified by reading both bodies with If-Match and comparing SHA-256; ETags
// from different encryption schemes or multipart layouts are not comparable.
// Source and target must remain quiescent for the duration of final acceptance:
// individual conditional reads cannot provide an atomic cross-cluster snapshot.
func Run(ctx context.Context, oldCli, newCli *s3.Client, bucket string, opt Options) (Result, error) {
	if opt.Workers <= 0 {
		opt.Workers = config.DefaultWorkers
	}
	if opt.Writer == nil {
		opt.Writer = io.Discard
	}
	res := Result{Bucket: bucket}
	if err := cluster.HeadBucket(ctx, oldCli, bucket); err != nil {
		return res, err
	}
	if _, err := newCli.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: awsv2.String(bucket)}); err != nil {
		return res, fmt.Errorf("head target bucket %q: %w", bucket, err)
	}

	var db *sql.DB
	var keyBatch []string
	flushKeys := func(ctx context.Context) error {
		if db == nil || len(keyBatch) == 0 {
			return nil
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO src(key) VALUES(?)`)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		defer stmt.Close()
		for _, k := range keyBatch {
			if _, err := stmt.ExecContext(ctx, k); err != nil {
				_ = tx.Rollback()
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		keyBatch = keyBatch[:0]
		return nil
	}
	if opt.ReportExtra {
		if opt.TempDir != "" {
			if err := os.MkdirAll(opt.TempDir, 0o755); err != nil {
				return res, fmt.Errorf("create diff temp dir %s: %w", opt.TempDir, err)
			}
		}
		file, err := os.CreateTemp(opt.TempDir, "migration-diff-*.db")
		if err != nil {
			return res, err
		}
		tmp := file.Name()
		defer func() {
			_ = os.Remove(tmp)
			_ = os.Remove(tmp + "-wal")
			_ = os.Remove(tmp + "-shm")
		}()
		if err := file.Chmod(0o600); err != nil {
			_ = file.Close()
			return res, err
		}
		if err := file.Close(); err != nil {
			return res, err
		}
		db, err = sql.Open("sqlite", store.SQLiteURI(tmp, "rwc", "journal_mode(WAL)", "busy_timeout(5000)"))
		if err != nil {
			return res, err
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		if _, err := db.ExecContext(ctx, `CREATE TABLE src (key TEXT PRIMARY KEY) WITHOUT ROWID`); err != nil {
			return res, err
		}
		keyBatch = make([]string, 0, 500)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan listed, config.JobBuffer(opt.Workers))
	var mu sync.Mutex
	var firstErr error
	fail := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
		cancel()
	}
	var wg sync.WaitGroup
	for i := 0; i < opt.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range jobs {
				if ctx.Err() != nil {
					return
				}
				head, err := newCli.HeadObject(ctx, &s3.HeadObjectInput{Bucket: awsv2.String(bucket), Key: awsv2.String(item.key)})
				if err != nil {
					if s3client.IsNotFound(err) {
						if err := record(&mu, &res, opt.IssuesJSONL, Issue{Key: item.key, Kind: "missing", Detail: "not on target"}); err != nil {
							fail(err)
							return
						}
						continue
					}
					fail(fmt.Errorf("head target %q: %w", item.key, err))
					return
				}
				if head.ContentLength == nil || *head.ContentLength != item.size {
					if err := record(&mu, &res, opt.IssuesJSONL, Issue{Key: item.key, Kind: "size", Detail: fmt.Sprintf("src=%d dst=%d", item.size, deref(head.ContentLength))}); err != nil {
						fail(err)
						return
					}
					continue
				}
				sourceHead, err := oldCli.HeadObject(ctx, &s3.HeadObjectInput{
					Bucket: awsv2.String(bucket), Key: awsv2.String(item.key), IfMatch: awsv2.String(item.etag),
				})
				if err != nil {
					fail(fmt.Errorf("head source %q: %w", item.key, err))
					return
				}
				if sourceHead.ContentLength == nil || *sourceHead.ContentLength != item.size ||
					strings.Trim(awsv2.ToString(sourceHead.ETag), `"`) != strings.Trim(item.etag, `"`) {
					fail(fmt.Errorf("source %q changed after listing", item.key))
					return
				}
				if !s3client.MetadataEqual(sourceHead, head) {
					if err := record(&mu, &res, opt.IssuesJSONL, Issue{Key: item.key, Kind: "metadata", Detail: "preserved headers or user metadata differ"}); err != nil {
						fail(err)
						return
					}
					continue
				}
				srcDigest, err := s3client.Digest(ctx, oldCli, bucket, item.key, item.size, item.etag)
				if err != nil {
					fail(fmt.Errorf("verify source %q: %w", item.key, err))
					return
				}
				dstDigest, err := s3client.Digest(ctx, newCli, bucket, item.key, item.size, awsv2.ToString(head.ETag))
				if err != nil {
					fail(fmt.Errorf("verify target %q: %w", item.key, err))
					return
				}
				if srcDigest != dstDigest {
					if err := record(&mu, &res, opt.IssuesJSONL, Issue{Key: item.key, Kind: "content", Detail: fmt.Sprintf("sha256 src=%x dst=%x", srcDigest, dstDigest)}); err != nil {
						fail(err)
						return
					}
					continue
				}
				mu.Lock()
				res.OK++
				mu.Unlock()
			}
		}()
	}

	walkErr := cluster.WalkObjectsWithMaxKeys(ctx, oldCli, bucket, opt.ListMaxKeys, func(contents []types.Object) error {
		for _, obj := range contents {
			key := awsv2.ToString(obj.Key)
			item := listed{key: key, size: *obj.Size, etag: awsv2.ToString(obj.ETag)}
			if opt.ReportExtra {
				keyBatch = append(keyBatch, item.key)
				if len(keyBatch) >= 500 {
					if err := flushKeys(ctx); err != nil {
						return fmt.Errorf("record source %q: %w", key, err)
					}
				}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case jobs <- item:
			}
		}
		return nil
	})
	if walkErr != nil {
		fail(fmt.Errorf("list source: %w", walkErr))
	} else if opt.ReportExtra {
		if err := flushKeys(ctx); err != nil {
			fail(fmt.Errorf("record source batch: %w", err))
		}
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return res, firstErr
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}

	if opt.ReportExtra {
		err := cluster.WalkObjectsWithMaxKeys(ctx, newCli, bucket, opt.ListMaxKeys, func(contents []types.Object) error {
			for _, obj := range contents {
				key := awsv2.ToString(obj.Key)
				var n int
				if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM src WHERE key = ?`, key).Scan(&n); err != nil {
					return err
				}
				if n == 0 {
					if err := record(&mu, &res, opt.IssuesJSONL, Issue{Key: key, Kind: "extra", Detail: "only on target"}); err != nil {
						return err
					}
				}
			}
			return nil
		})
		if err != nil {
			return res, fmt.Errorf("list target: %w", err)
		}
	}
	return res, printResult(opt.Writer, res)
}

// RunExtraBucket lists a bucket that exists only on the target and reports
// its objects (or the empty bucket itself) as target-only extras.
func RunExtraBucket(ctx context.Context, newCli *s3.Client, bucket string, opt Options) (Result, error) {
	if opt.Writer == nil {
		opt.Writer = io.Discard
	}
	res := Result{Bucket: bucket}
	if _, err := newCli.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: awsv2.String(bucket)}); err != nil {
		return res, fmt.Errorf("head target bucket %q: %w", bucket, err)
	}
	var mu sync.Mutex
	err := cluster.WalkObjectsWithMaxKeys(ctx, newCli, bucket, opt.ListMaxKeys, func(contents []types.Object) error {
		for _, obj := range contents {
			key := awsv2.ToString(obj.Key)
			if err := record(&mu, &res, opt.IssuesJSONL, Issue{Key: key, Kind: "extra", Detail: "only on target (bucket missing on source)"}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return res, fmt.Errorf("list target: %w", err)
	}
	if res.Extra == 0 {
		if err := record(&mu, &res, opt.IssuesJSONL, Issue{Key: "", Kind: "extra", Detail: "bucket only on target"}); err != nil {
			return res, err
		}
	}
	return res, printResult(opt.Writer, res)
}

func decodeKey(key string, encoding types.EncodingType) (string, error) {
	if encoding != types.EncodingTypeUrl {
		return key, nil
	}
	decoded, err := url.QueryUnescape(key)
	if err != nil {
		return "", fmt.Errorf("invalid URL-encoded object key %q: %w", key, err)
	}
	return decoded, nil
}

func record(mu *sync.Mutex, res *Result, output io.Writer, issue Issue) error {
	mu.Lock()
	defer mu.Unlock()
	switch issue.Kind {
	case "missing":
		res.Missing++
	case "size":
		res.SizeMismatch++
	case "content":
		res.ContentMismatch++
	case "metadata":
		res.MetadataMismatch++
	case "extra":
		res.Extra++
	}
	if len(res.Issues) < maxPrinted {
		res.Issues = append(res.Issues, issue)
	}
	if output != nil {
		entry := struct {
			Bucket string `json:"bucket"`
			Key    string `json:"key"`
			Kind   string `json:"kind"`
			Detail string `json:"detail"`
		}{res.Bucket, issue.Key, issue.Kind, issue.Detail}
		if err := json.NewEncoder(output).Encode(entry); err != nil {
			return fmt.Errorf("write diff JSONL: %w", err)
		}
	}
	return nil
}

func printResult(w io.Writer, res Result) error {
	var report bytes.Buffer
	fmt.Fprintf(&report, "=== diff %s ===\n", res.Bucket)
	fmt.Fprintf(&report, "ok=%d  missing=%d  size_mismatch=%d  etag_mismatch=%d  content_mismatch=%d  metadata_mismatch=%d  extra_on_target=%d\n",
		res.OK, res.Missing, res.SizeMismatch, res.ETagMismatch, res.ContentMismatch, res.MetadataMismatch, res.Extra)
	fmt.Fprintf(&report, "一致=%d  缺失=%d  大小不一致=%d  内容SHA256不一致=%d  元数据不一致=%d  仅目标有=%d\n",
		res.OK, res.Missing, res.SizeMismatch, res.ContentMismatch, res.MetadataMismatch, res.Extra)
	for _, issue := range res.Issues {
		fmt.Fprintf(&report, "  %-8s %q  %s\n", issue.Kind, issue.Key, issue.Detail)
	}
	hidden := res.Missing + res.SizeMismatch + res.ETagMismatch + res.ContentMismatch + res.MetadataMismatch + res.Extra - int64(len(res.Issues))
	if hidden > 0 {
		fmt.Fprintf(&report, "  ... and %d more issues / 还有 %d 条未打印\n", hidden, hidden)
	}
	_, err := report.WriteTo(w)
	if err != nil {
		return fmt.Errorf("write diff report: %w", err)
	}
	return nil
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
