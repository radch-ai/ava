package modelcatalog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// mapFetchTimeout bounds the whole-catalog download the URL map is
// built from: ~14 MB, larger than any single provider document.
const mapFetchTimeout = 60 * time.Second

// get performs one catalog GET through client. The context timeout is
// the only deadline. A non-200 status or a body past the size cap is an
// error; the body is read capped so an oversized reply is never
// buffered whole.
func get(ctx context.Context, client *http.Client, url string, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("catalog endpoint returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, catalogMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > catalogMaxBytes {
		return nil, errors.New("catalog body exceeds the size cap")
	}
	return body, nil
}
