package s3client

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/rustfs/migration/internal/config"
)

func TestStalledUploadWriteTimesOut(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	conn := &writeTimeoutConn{Conn: client, timeout: 30 * time.Millisecond}
	_, err := conn.Write([]byte("the peer never reads"))
	var timeout net.Error
	if !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("stalled upload: %v", err)
	}
}

func TestStalledBodyReadTimesOut(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer s.Close()
	c := &http.Client{Transport: idleTimeoutTransport{base: http.DefaultTransport, timeout: 30 * time.Millisecond}}
	resp, err := c.Get(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, err = io.ReadAll(resp.Body)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stalled read: %v", err)
	}
}

func TestBandwidthPacingBetweenReadsDoesNotTimeOut(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ab") }))
	defer s.Close()
	c := &http.Client{Transport: idleTimeoutTransport{base: http.DefaultTransport, timeout: 30 * time.Millisecond}}
	resp, err := c.Get(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 1)
	if _, err = io.ReadFull(resp.Body, buf); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	if _, err = io.ReadFull(resp.Body, buf); err != nil {
		t.Fatal(err)
	}
	if buf[0] != 'b' {
		t.Fatal("wrong body")
	}
}

func TestListObjectsResponseHeaderTimeoutAndRetryRecovery(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		// Simulate a cold HDD bucket listing whose first 3 attempts exceed an 80ms
		// header timeout while warming directory metadata, then succeed on attempt 4.
		if n <= 3 {
			select {
			case <-time.After(250 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>writ</Name><IsTruncated>false</IsTruncated><Contents><Key>doc.docx</Key><Size>12</Size></Contents></ListBucketResult>`)
	}))
	defer srv.Close()

	ctx := context.Background()
	ep := config.Endpoint{Endpoint: srv.URL, Region: "us-east-1", AccessKey: "a", SecretKey: "b"}

	// With only 3 attempts and a tight header timeout, all 3 attempts time out.
	shortCli, err := NewWithOptions(ctx, ep, ClientOptions{
		ResponseHeaderTimeout: 80 * time.Millisecond,
		MaxAttempts:           3,
	})
	if err != nil {
		t.Fatal(err)
	}
	shortCli = s3.New(shortCli.Options(), func(o *s3.Options) {
		o.Retryer = retry.NewStandard(func(ro *retry.StandardOptions) {
			ro.MaxAttempts = 3
			ro.MaxBackoff = 5 * time.Millisecond
		})
	})
	_, err = shortCli.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("writ")})
	if err == nil || !strings.Contains(err.Error(), "timeout awaiting response headers") {
		t.Fatalf("expected response header timeout with 3 attempts, got %v", err)
	}

	// With MaxAttempts=5 (the new CLI default), attempt 4 succeeds after the 3 stalls.
	attempts.Store(0)
	recoverCli, err := NewWithOptions(ctx, ep, ClientOptions{
		ResponseHeaderTimeout: 80 * time.Millisecond,
		MaxAttempts:           5,
	})
	if err != nil {
		t.Fatal(err)
	}
	recoverCli = s3.New(recoverCli.Options(), func(o *s3.Options) {
		o.Retryer = retry.NewStandard(func(ro *retry.StandardOptions) {
			ro.MaxAttempts = 5
			ro.MaxBackoff = 5 * time.Millisecond
		})
	})
	out, err := recoverCli.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("writ")})
	if err != nil {
		t.Fatalf("expected recovery on attempt 4, got %v", err)
	}
	if len(out.Contents) != 1 || aws.ToString(out.Contents[0].Key) != "doc.docx" || attempts.Load() != 4 {
		t.Fatalf("unexpected output: attempts=%d contents=%+v", attempts.Load(), out.Contents)
	}

	// Raising ResponseHeaderTimeout lets even the slow 250ms first page succeed on attempt 1.
	attempts.Store(0)
	patientCli, err := NewWithOptions(ctx, ep, ClientOptions{
		ResponseHeaderTimeout: time.Second,
		MaxAttempts:           1,
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err = patientCli.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String("writ")})
	if err != nil || len(out.Contents) != 1 || attempts.Load() != 1 {
		t.Fatalf("patient header timeout should succeed on attempt 1: attempts=%d err=%v", attempts.Load(), err)
	}
}

func TestRetryQuotaDoesNotExhaustAcrossSustainedTransientTimeouts(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]bool{}
	markFirst := func(k string) bool {
		mu.Lock()
		defer mu.Unlock()
		if seen[k] {
			return false
		}
		seen[k] = true
		return true
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Stall the first attempt of every distinct prefix past the 100ms header
		// timeout, and answer the retry immediately. Over 64 logical operations
		// (64 * 10 = 640 timeout cost > 500 default SDK quota, 0 refunded), the
		// SDK's default retry rate limiter would fail later operations.
		prefix := r.URL.Query().Get("prefix")
		if markFirst(prefix) {
			select {
			case <-time.After(300 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>writ</Name><IsTruncated>false</IsTruncated></ListBucketResult>`)
	}))
	defer srv.Close()

	cli, err := NewWithOptions(context.Background(), config.Endpoint{
		Endpoint: srv.URL, Region: "us-east-1", AccessKey: "a", SecretKey: "b",
	}, ClientOptions{
		IdlePerHost:           16,
		ResponseHeaderTimeout: 100 * time.Millisecond,
		MaxAttempts:           2,
	})
	if err != nil {
		t.Fatal(err)
	}

	const workers = 16
	const perWorker = 4
	errCh := make(chan error, workers*perWorker)
	doneCh := make(chan struct{}, workers)
	for w := 0; w < workers; w++ {
		w := w
		go func() {
			defer func() { doneCh <- struct{}{} }()
			for i := 0; i < perWorker; i++ {
				pfx := fmt.Sprintf("w%d-i%d", w, i)
				_, err := cli.ListObjectsV2(context.Background(), &s3.ListObjectsV2Input{
					Bucket: aws.String("writ"),
					Prefix: aws.String(pfx),
				})
				if err != nil {
					errCh <- fmt.Errorf("%s: %w", pfx, err)
					return
				}
			}
		}()
	}
	for w := 0; w < workers; w++ {
		<-doneCh
	}
	close(errCh)
	for err := range errCh {
		t.Fatalf("transient timeout was not retried (retry quota exhausted?): %v", err)
	}
}

func TestCustomCABundleEnvWorksWithPooledTransport(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead && r.URL.Path == "/secure-bucket" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>secure-bucket</Name><IsTruncated>false</IsTruncated></ListBucketResult>`)
	}))
	defer tlsSrv.Close()

	caFile := filepath.Join(t.TempDir(), "ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsSrv.Certificate().Raw})
	if err := os.WriteFile(caFile, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CA_BUNDLE", caFile)

	cli, err := NewWithOptions(context.Background(), config.Endpoint{
		Endpoint: tlsSrv.URL, Region: "us-east-1", AccessKey: "a", SecretKey: "b",
	}, ClientOptions{MaxAttempts: 2})
	if err != nil {
		t.Fatalf("NewWithOptions failed with AWS_CA_BUNDLE set: %v", err)
	}
	if _, err := cli.HeadBucket(context.Background(), &s3.HeadBucketInput{Bucket: aws.String("secure-bucket")}); err != nil {
		t.Fatalf("HeadBucket over custom-CA TLS failed: %v", err)
	}
}

func TestDefaultTransportTimeouts(t *testing.T) {
	tr := pooledTransport(0)
	if tr.ResponseHeaderTimeout != 60*time.Second {
		t.Fatalf("default ResponseHeaderTimeout = %s, want 60s", tr.ResponseHeaderTimeout)
	}
}
