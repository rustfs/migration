package s3client

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/rustfs/migration/internal/config"
)

const defaultIOTimeout = 90 * time.Second

// ClientOptions configures connection pooling, HTTP timeouts, and S3 retries.
// Zero values select safe defaults.
type ClientOptions struct {
	IdlePerHost           int
	ResponseHeaderTimeout time.Duration
	MaxAttempts           int
}

// New builds an S3 client for a self-hosted, S3-compatible endpoint
// (RustFS / MinIO style). Path-style addressing is forced on.
// The HTTP idle pool is sized for the default worker fan-out.
func New(ctx context.Context, ep config.Endpoint) (*s3.Client, error) {
	return NewWithOptions(ctx, ep, ClientOptions{})
}

// NewWithPool is New with an explicit per-host idle-connection hint.
// idlePerHost <= 0 selects a default large enough for workers=16 and
// multipart_concurrency=4. This does not cap in-flight requests; the worker
// pool and the part semaphore do that. A larger idle pool just avoids
// reconnecting on every object when MaxIdleConnsPerHost would otherwise
// stay at the Go default of 2.
func NewWithPool(ctx context.Context, ep config.Endpoint, idlePerHost int) (*s3.Client, error) {
	return NewWithOptions(ctx, ep, ClientOptions{IdlePerHost: idlePerHost})
}

// NewWithOptions builds an S3 client with explicit pool, timeout, and retry settings.
func NewWithOptions(ctx context.Context, ep config.Endpoint, opts ClientOptions) (*s3.Client, error) {
	headerTimeout := opts.ResponseHeaderTimeout
	if headerTimeout <= 0 {
		headerTimeout = config.DefaultResponseHeaderTimeout
	}
	ioTimeout := max(defaultIOTimeout, headerTimeout)

	// Self-hosted clusters have no EC2 IMDS; disable it on the config loader
	// without mutating process-wide environment variables across goroutines.
	// Pass a BuildableClient so AWS_CA_BUNDLE / ca_bundle custom RootCAs can be
	// attached by LoadDefaultConfig before we clone and tune the transport.
	cfg, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion(ep.Region),
		awsconfig.WithEC2IMDSClientEnableState(imds.ClientDisabled),
		awsconfig.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(ep.AccessKey, ep.SecretKey, ep.SessionToken),
		),
		awsconfig.WithHTTPClient(awshttp.NewBuildableClient()),
	)
	if err != nil {
		return nil, fmt.Errorf("aws config: %w", err)
	}

	var baseTransport *http.Transport
	if bc, ok := cfg.HTTPClient.(*awshttp.BuildableClient); ok {
		baseTransport = bc.GetTransport()
	}
	tr := pooledTransportFrom(baseTransport, opts.IdlePerHost, headerTimeout, ioTimeout)
	httpClient := &http.Client{
		Transport: idleTimeoutTransport{base: tr, timeout: ioTimeout},
	}

	maxAttempts := opts.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = cfg.RetryMaxAttempts
	}
	if maxAttempts <= 0 {
		maxAttempts = retry.DefaultMaxAttempts
	}

	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = awsv2.String(ep.Endpoint)
		o.UsePathStyle = true
		o.HTTPClient = httpClient
		// Disable the SDK's shared 500-token client retry quota so transient
		// cluster stalls across concurrent workers or multi-hour scans do not
		// exhaust tokens and silently stop retrying later pages/objects.
		o.Retryer = retry.NewStandard(func(ro *retry.StandardOptions) {
			ro.MaxAttempts = maxAttempts
			ro.RateLimiter = ratelimit.None
		})
		// Avoid assuming optional checksum extensions on S3-compatible servers.
		// Migration and diff verify full SHA-256 content independently.
		o.RequestChecksumCalculation = awsv2.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = awsv2.ResponseChecksumValidationWhenRequired
	})
	return client, nil
}

func pooledTransport(idlePerHost int) *http.Transport {
	return pooledTransportFrom(nil, idlePerHost, config.DefaultResponseHeaderTimeout, max(defaultIOTimeout, config.DefaultResponseHeaderTimeout))
}

func pooledTransportFrom(base *http.Transport, idlePerHost int, headerTimeout, writeTimeout time.Duration) *http.Transport {
	if idlePerHost <= 0 {
		idlePerHost = config.DefaultWorkers * config.DefaultMultipartConcurrency
	}
	if idlePerHost < 2 {
		idlePerHost = 2
	}
	if idlePerHost > 1024 {
		idlePerHost = 1024
	}
	var tr *http.Transport
	switch {
	case base != nil:
		tr = base.Clone()
	case http.DefaultTransport != nil:
		if def, ok := http.DefaultTransport.(*http.Transport); ok {
			tr = def.Clone()
		} else {
			tr = &http.Transport{}
		}
	default:
		tr = &http.Transport{}
	}
	tr.MaxIdleConnsPerHost = idlePerHost
	tr.ResponseHeaderTimeout = headerTimeout
	// HTTP/1 gives each upload its own connection write deadline. HTTP/2
	// stream flow-control waits cannot be bounded by a socket WriteDeadline.
	tr.ForceAttemptHTTP2 = false
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetHTTP1(true)
	dial := tr.DialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return &writeTimeoutConn{Conn: conn, timeout: writeTimeout}, nil
	}
	if tr.MaxIdleConns < idlePerHost*2 {
		tr.MaxIdleConns = idlePerHost * 2
	}
	return tr
}
