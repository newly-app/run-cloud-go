package runcloud

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"
)

// VolumeOperation limits the use of a signed file URL.
type VolumeOperation string

const (
	VolumeDownload VolumeOperation = "download"
	VolumeUpload   VolumeOperation = "upload"
	VolumeCreate   VolumeOperation = "create"
	VolumeShare    VolumeOperation = "share"
)

type VolumeURLOptions struct {
	OrgID     string
	Operation VolumeOperation
}

// VolumeLink grants access until ExpiresAt. Keep the URL out of logs.
type VolumeLink struct {
	URL       string    `json:"url"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type VolumeUploadOptions struct {
	OrgID      string
	CreateOnly bool // refuse overwriting an existing file
}

type VolumeDownloadOptions struct {
	OrgID    string
	MaxBytes int64 // positive values require a known, unencoded length within this limit
}

// VolumeURL signs one operation. Use GET for downloads and shares, PUT for
// uploads, and PUT with If-None-Match: * for create-only URLs.
func (c *Client) VolumeURL(ctx context.Context, id, key string, options VolumeURLOptions) (VolumeLink, error) {
	switch options.Operation {
	case VolumeDownload, VolumeShare, VolumeUpload, VolumeCreate:
	default:
		return VolumeLink{}, errors.New("runcloud: invalid Drive URL operation")
	}
	if !validVolumeFile(key) {
		return VolumeLink{}, errors.New("runcloud: expected a Drive file key")
	}
	p, err := volumePath(id, "/url", options.OrgID, nil)
	if err != nil {
		return VolumeLink{}, err
	}
	body := map[string]string{"operation": string(options.Operation), "key": key}
	var link VolumeLink
	if err := c.request(ctx, http.MethodPost, p, body, nil, &link); err != nil {
		return VolumeLink{}, err
	}
	target, err := url.Parse(link.URL)
	if err != nil || target.Scheme != "https" || target.Hostname() == "" || target.User != nil || !link.ExpiresAt.After(time.Now()) {
		return VolumeLink{}, errors.New("runcloud: invalid or expired Drive URL")
	}
	return link, nil
}

// UploadVolumeFile uploads one file. Use a mount for large files.
func (c *Client) UploadVolumeFile(ctx context.Context, id, key string, data []byte, options VolumeUploadOptions) error {
	op := VolumeUpload
	if options.CreateOnly {
		op = VolumeCreate
	}
	resp, err := c.volumeTransfer(ctx, id, key, VolumeURLOptions{OrgID: options.OrgID, Operation: op}, bytes.NewReader(data))
	if err != nil {
		return err
	}
	confirmed := resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusNoContent
	if err := resp.Body.Close(); err != nil || !confirmed {
		return errors.New("runcloud: could not confirm Drive upload")
	}
	return nil
}

// DownloadVolumeFile reads a file into memory. Set MaxBytes to limit buffering.
func (c *Client) DownloadVolumeFile(ctx context.Context, id, key string, options VolumeDownloadOptions) ([]byte, error) {
	if options.MaxBytes < 0 {
		return nil, errors.New("runcloud: MaxBytes cannot be negative")
	}
	resp, err := c.volumeTransfer(ctx, id, key, VolumeURLOptions{OrgID: options.OrgID, Operation: VolumeDownload}, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	size := resp.ContentLength
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Range") != "" || resp.Header.Get("Content-Encoding") != "" ||
		(options.MaxBytes > 0 && (size < 0 || size > options.MaxBytes)) {
		return nil, errors.New("runcloud: unexpected Drive download length or encoding")
	}
	var source io.Reader = resp.Body
	if options.MaxBytes > 0 {
		source = io.LimitReader(source, options.MaxBytes)
	}
	data, err := io.ReadAll(source)
	if err != nil || (size >= 0 && int64(len(data)) != size) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("runcloud: incomplete Drive download")
	}
	return data, nil
}

// File requests authenticate only with their signed URL. Do not forward API
// headers, cookies or redirects, or include signed URLs in returned errors.
func (c *Client) volumeTransfer(ctx context.Context, id, key string, opts VolumeURLOptions, body io.Reader) (*http.Response, error) {
	link, err := c.VolumeURL(ctx, id, key, opts)
	if err != nil {
		return nil, err
	}
	method := http.MethodGet
	if body != nil {
		method = http.MethodPut
	}
	req, err := http.NewRequestWithContext(ctx, method, link.URL, body)
	if err != nil {
		return nil, errors.New("runcloud: invalid Drive URL")
	}
	if opts.Operation == VolumeCreate {
		req.Header.Set("If-None-Match", "*")
	}
	req.Header.Set("Accept-Encoding", "identity")
	client := *c.httpClient
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("runcloud: Drive transfer failed")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		resp.Body.Close()
		return nil, &Error{Status: resp.StatusCode, Detail: "Drive " + string(opts.Operation) + " failed"}
	}
	return resp, nil
}
