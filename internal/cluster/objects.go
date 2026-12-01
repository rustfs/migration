package cluster

import (
	"context"
	"fmt"
	"net/url"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

const (
	// DefaultListMaxKeys is the default S3 ListObjectsV2 page size. Keeping pages
	// at 100 keys prevents slow HDD metadata scans or oversized default pages
	// (such as 10,000 keys) from stalling HTTP response headers.
	DefaultListMaxKeys = 100
	maxListMaxKeys     = 1000
)

// WalkObjects passes one decoded listing page at a time to visit using the
// default 100-key page size. Request URL encoding so even keys containing
// characters forbidden in XML can be listed.
func WalkObjects(ctx context.Context, cli *s3.Client, bucket string, visit func([]types.Object) error) error {
	return WalkObjectsWithMaxKeys(ctx, cli, bucket, DefaultListMaxKeys, visit)
}

// WalkObjectsWithMaxKeys is WalkObjects with an explicit ListObjectsV2 MaxKeys
// cap (1..1000; values <= 0 use DefaultListMaxKeys).
func WalkObjectsWithMaxKeys(ctx context.Context, cli *s3.Client, bucket string, maxKeys int, visit func([]types.Object) error) error {
	if maxKeys <= 0 {
		maxKeys = DefaultListMaxKeys
	}
	if maxKeys > maxListMaxKeys {
		maxKeys = maxListMaxKeys
	}
	input := &s3.ListObjectsV2Input{
		Bucket:       aws.String(bucket),
		EncodingType: types.EncodingTypeUrl,
		MaxKeys:      aws.Int32(int32(maxKeys)),
	}
	seenTokens := make(map[string]struct{})
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := cli.ListObjectsV2(ctx, input)
		if err != nil {
			return err
		}
		if name := aws.ToString(page.Name); name != "" && name != bucket {
			return fmt.Errorf("list page bucket mismatch: requested %q, server returned %q", bucket, name)
		}
		if page.IsTruncated == nil {
			return fmt.Errorf("incomplete listing for bucket %q: missing IsTruncated", bucket)
		}
		if aws.ToBool(page.IsTruncated) {
			next := aws.ToString(page.NextContinuationToken)
			if _, exists := seenTokens[next]; next == "" || exists {
				return fmt.Errorf("truncated listing for bucket %q has a missing or repeated continuation token", bucket)
			}
			seenTokens[next] = struct{}{}
		}
		for i := range page.Contents {
			obj := &page.Contents[i]
			if aws.ToString(obj.Key) == "" || obj.Size == nil || *obj.Size < 0 {
				return fmt.Errorf("invalid object in listing for bucket %q: missing key or invalid size", bucket)
			}
			if page.EncodingType == types.EncodingTypeUrl {
				// Some S3 servers encode spaces as +, others as %20.
				// A literal plus is encoded as %2B in either form.
				key, err := url.QueryUnescape(*obj.Key)
				if err != nil {
					return fmt.Errorf("decode key %q: %w", *obj.Key, err)
				}
				obj.Key = &key
			}
		}
		if err := visit(page.Contents); err != nil {
			return err
		}
		if !aws.ToBool(page.IsTruncated) {
			return nil
		}
		input.ContinuationToken = page.NextContinuationToken
	}
}
