package s3client

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/ratelimit"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/logging"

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

	cfg, baseTransport, err := loadAWSConfig(ctx, ep, opts.MaxAttempts)
	if err != nil {
		return nil, err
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
	retryer := retry.NewStandard(func(ro *retry.StandardOptions) {
		ro.MaxAttempts = maxAttempts
		ro.RateLimiter = ratelimit.None
	})

	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.BaseEndpoint = awsv2.String(ep.Endpoint)
		o.UsePathStyle = true
		o.HTTPClient = httpClient
		// Clear any RetryMaxAttempts inherited from AWS_MAX_ATTEMPTS or shared
		// AWS config profiles so s3.New's finalizeRetryMaxAttempts does not
		// overwrite our resolved retryer budget after this callback.
		o.RetryMaxAttempts = 0
		// Disable the SDK's shared 500-token client retry quota so transient
		// cluster stalls across concurrent workers or multi-hour scans do not
		// exhaust tokens and silently stop retrying later pages/objects.
		o.Retryer = retryer
		// Avoid assuming optional checksum extensions on S3-compatible servers.
		// Migration and diff verify full SHA-256 content independently.
		o.RequestChecksumCalculation = awsv2.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = awsv2.ResponseChecksumValidationWhenRequired
	})
	return client, nil
}

func loadAWSConfig(ctx context.Context, ep config.Endpoint, explicitMaxAttempts int) (awsv2.Config, *http.Transport, error) {
	staticCreds := credentials.NewStaticCredentialsProvider(ep.AccessKey, ep.SecretKey, ep.SessionToken)

	// When the caller already resolved MaxAttempts (e.g. via --max-attempts or
	// MAX_ATTEMPTS overriding an invalid or whitespace-padded AWS_MAX_ATTEMPTS),
	// LoadDefaultConfig would re-parse AWS_MAX_ATTEMPTS via NewEnvConfig and fail.
	// Load shared-config and custom-CA settings directly without mutating process
	// environment variables when AWS_MAX_ATTEMPTS is non-empty and unparseable by SDK.
	if explicitMaxAttempts > 0 {
		if raw, ok := os.LookupEnv("AWS_MAX_ATTEMPTS"); ok && raw != "" {
			if _, err := strconv.ParseInt(raw, 10, 64); err != nil {
				return loadAWSConfigWithoutEnvMaxAttempts(ctx, ep, staticCreds)
			}
		}
	}

	loadOpts := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRegion(ep.Region),
		awsconfig.WithEC2IMDSClientEnableState(imds.ClientDisabled),
		awsconfig.WithCredentialsProvider(staticCreds),
		awsconfig.WithHTTPClient(awshttp.NewBuildableClient()),
	}
	if explicitMaxAttempts > 0 {
		preset := retry.NewStandard(func(ro *retry.StandardOptions) {
			ro.MaxAttempts = explicitMaxAttempts
			ro.RateLimiter = ratelimit.None
		})
		loadOpts = append(loadOpts, awsconfig.WithRetryer(func() awsv2.Retryer { return preset }))
	}
	// Self-hosted clusters have no EC2 IMDS; disable it on the config loader
	// without mutating process-wide environment variables across goroutines.
	// Pass a BuildableClient so AWS_CA_BUNDLE / ca_bundle custom RootCAs can be
	// attached by LoadDefaultConfig before we clone and tune the transport.
	cfg, err := awsconfig.LoadDefaultConfig(ctx, loadOpts...)
	if err != nil {
		return awsv2.Config{}, nil, fmt.Errorf("aws config: %w", err)
	}
	var baseTransport *http.Transport
	if bc, ok := cfg.HTTPClient.(*awshttp.BuildableClient); ok {
		baseTransport = bc.GetTransport()
	}
	return cfg, baseTransport, nil
}

func loadAWSConfigWithoutEnvMaxAttempts(ctx context.Context, ep config.Endpoint, creds awsv2.CredentialsProvider) (awsv2.Config, *http.Transport, error) {
	explicitProfile := os.Getenv("AWS_PROFILE") != ""
	profile := firstNonEmpty(os.Getenv("AWS_PROFILE"), os.Getenv("AWS_DEFAULT_PROFILE"), awsconfig.DefaultSharedConfigProfile)
	var cfgFiles, credFiles []string
	if f := os.Getenv("AWS_CONFIG_FILE"); f != "" {
		cfgFiles = []string{f}
	}
	if f := os.Getenv("AWS_SHARED_CREDENTIALS_FILE"); f != "" {
		credFiles = []string{f}
	}
	sharedCfg, err := awsconfig.LoadSharedConfigProfile(ctx, profile, func(o *awsconfig.LoadSharedConfigOptions) {
		o.ConfigFiles = cfgFiles
		o.CredentialsFiles = credFiles
	})
	if err != nil {
		var notExist awsconfig.SharedConfigProfileNotExistError
		if explicitProfile || !errors.As(err, &notExist) {
			return awsv2.Config{}, nil, fmt.Errorf("aws config: %w", err)
		}
		sharedCfg = awsconfig.SharedConfig{}
	}

	bc := awshttp.NewBuildableClient()
	if caPath := firstNonEmpty(os.Getenv("AWS_CA_BUNDLE"), sharedCfg.CustomCABundle); caPath != "" {
		pemBytes, err := os.ReadFile(caPath)
		if err != nil {
			return awsv2.Config{}, nil, fmt.Errorf("aws config: read custom CA bundle %s: %w", caPath, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return awsv2.Config{}, nil, fmt.Errorf("aws config: failed to load custom CA bundle PEM file %s", caPath)
		}
		bc = bc.WithTransportOptions(func(tr *http.Transport) {
			if tr.TLSClientConfig == nil {
				tr.TLSClientConfig = &tls.Config{}
			}
			tr.TLSClientConfig.RootCAs = pool
		})
	}

	cfg := awsv2.Config{
		Region:      firstNonEmpty(ep.Region, os.Getenv("AWS_REGION"), os.Getenv("AWS_DEFAULT_REGION"), sharedCfg.Region),
		Credentials: creds,
		HTTPClient:  bc,
		Logger:      logging.NewStandardLogger(os.Stderr),
		AppID:       firstNonEmpty(os.Getenv("AWS_SDK_UA_APP_ID"), sharedCfg.AppID),
	}
	return cfg, bc.GetTransport(), nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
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
