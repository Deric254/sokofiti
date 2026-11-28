package blob

import (
	"errors"
	"fmt"
	"net/url"
	"time"
)

// Open builds the Store a service should use from its environment.
//
//	S3_ENDPOINT (+ S3_BUCKET, S3_ACCESS_KEY, S3_SECRET_KEY, S3_REGION)  any S3-compatible store; Cloudflare R2 in production
//	BLOB_DIR                                                           a local directory; development and CI only
//
// Exactly one of the two must be set. The returned string says which store is in use, for the startup log.
func Open(getenv func(string) string, production bool) (Store, string, error) {
	endpoint, dir := getenv("S3_ENDPOINT"), getenv("BLOB_DIR")
	switch {
	case endpoint != "" && dir != "":
		return nil, "", errors.New("set either S3_ENDPOINT or BLOB_DIR, not both")
	case endpoint != "":
		u, err := url.Parse(endpoint)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, "", fmt.Errorf("S3_ENDPOINT %q is not an http(s) URL", endpoint)
		}
		var missing []string
		for _, n := range []string{"S3_BUCKET", "S3_ACCESS_KEY", "S3_SECRET_KEY"} {
			if getenv(n) == "" {
				missing = append(missing, n)
			}
		}
		if len(missing) > 0 {
			return nil, "", fmt.Errorf("S3_ENDPOINT is set but %v are missing", missing)
		}
		region := getenv("S3_REGION")
		if region == "" {
			region = "us-east-1"
		}
		return &S3{Endpoint: endpoint, Region: region, Bucket: getenv("S3_BUCKET"),
			AccessKey: getenv("S3_ACCESS_KEY"), SecretKey: getenv("S3_SECRET_KEY"), Now: time.Now}, "s3 " + u.Host, nil
	case dir != "":
		if production {
			return nil, "", errors.New("BLOB_DIR is for development only; production uses S3_ENDPOINT (Cloudflare R2)")
		}
		d, err := NewDir(dir)
		if err != nil {
			return nil, "", err
		}
		return d, "dir " + dir, nil
	}
	return nil, "", errors.New("no image storage configured: set S3_ENDPOINT (+ S3_BUCKET, S3_ACCESS_KEY, S3_SECRET_KEY) or, for development, BLOB_DIR")
}
