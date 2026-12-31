package s3

import (
	"context"
	"net/http"
)

// StartUpload starts an upload in parts, which the platform itself never does.
func (c *Client) StartUpload(ctx context.Context, bucket, key string) error {
	return c.do(ctx, http.MethodPost, bucket, key, map[string]string{"uploads": ""}, nil, nil, nil)
}
