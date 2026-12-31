package runcloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const transferKey = "clips/movie + #1.mp4"

// Use separate servers to check the actual API and signed request headers.
func transferClient(t *testing.T, operation VolumeOperation, handler http.HandlerFunc) *Client {
	t.Helper()
	store := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Referer") != "" {
			t.Error("sent API authorization to file storage")
		}
		if r.URL.Query().Get("signature") != "private-fixture" || r.URL.Path != "/object" {
			t.Error("unexpected file request")
		}
		handler(w, r)
	}))
	t.Cleanup(store.Close)
	c := volumeClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/run-cloud/volumes/studio/url" || r.URL.Query().Get("orgId") != "team+1" {
			t.Error("unexpected sign request")
		}
		expectVolumeBody(t, r, map[string]any{"operation": string(operation), "key": transferKey})
		json.NewEncoder(w).Encode(VolumeLink{URL: store.URL + "/object?signature=private-fixture", ExpiresAt: time.Now().UTC().Add(time.Minute)})
	})
	c.httpClient.Transport = store.Client().Transport
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(store.URL)
	if err != nil {
		t.Fatal(err)
	}
	jar.SetCookies(u, []*http.Cookie{{Name: "synthetic", Value: "session"}})
	c.httpClient.Jar = jar
	return c
}

func TestSignedVolumeTransfer(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		operation VolumeOperation
		data      string
		condition string
	}{
		{VolumeUpload, "", ""},
		{VolumeCreate, "hello", "*"},
	} {
		t.Run(string(tc.operation), func(t *testing.T) {
			c := transferClient(t, tc.operation, func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				if err != nil || string(data) != tc.data || r.Method != "PUT" || r.Header.Get("If-None-Match") != tc.condition {
					t.Error("incorrect upload")
				}
				w.WriteHeader(http.StatusNoContent)
			})
			if err := c.UploadVolumeFile(ctx, "studio", transferKey, []byte(tc.data), VolumeUploadOptions{OrgID: "team+1", CreateOnly: tc.operation == VolumeCreate}); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("download", func(t *testing.T) {
		c := transferClient(t, VolumeDownload, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "GET" || r.Header.Get("Accept-Encoding") != "identity" {
				t.Error("incorrect download")
			}
			fmt.Fprint(w, "hello")
		})
		data, err := c.DownloadVolumeFile(ctx, "studio", transferKey, VolumeDownloadOptions{OrgID: "team+1", MaxBytes: 5})
		if err != nil || string(data) != "hello" {
			t.Fatalf("download: %q, %v", data, err)
		}
	})
	t.Run("share", func(t *testing.T) {
		c := transferClient(t, VolumeShare, func(http.ResponseWriter, *http.Request) { t.Error("unexpected transfer") })
		link, err := c.VolumeURL(ctx, "studio", transferKey, VolumeURLOptions{OrgID: "team+1", Operation: VolumeShare})
		if err != nil || !link.ExpiresAt.After(time.Now()) || !strings.Contains(link.URL, "signature=") {
			t.Fatal("missing share URL")
		}
	})
}

func TestVolumeDownloadChecksLengthAndRedactsErrors(t *testing.T) {
	for _, name := range []string{"large", "unknown", "encoded", "partial", "truncated", "redirect", "expired"} {
		t.Run(name, func(t *testing.T) {
			c := transferClient(t, VolumeDownload, func(w http.ResponseWriter, r *http.Request) {
				switch name {
				case "large":
					fmt.Fprint(w, "too much data")
				case "unknown":
					w.(http.Flusher).Flush()
					fmt.Fprint(w, "abc")
				case "encoded":
					w.Header().Set("Content-Encoding", "gzip")
					fmt.Fprint(w, "abc")
				case "partial":
					w.Header().Set("Content-Range", "bytes 0-2/5")
					w.WriteHeader(http.StatusPartialContent)
					fmt.Fprint(w, "abc")
				case "truncated":
					w.Header().Set("Content-Length", "4")
					fmt.Fprint(w, "abc")
				case "redirect":
					http.Redirect(w, r, "/not-a-transfer", http.StatusTemporaryRedirect)
				case "expired":
					http.Error(w, "private-fixture", http.StatusForbidden)
				}
			})
			data, err := c.DownloadVolumeFile(context.Background(), "studio", transferKey, VolumeDownloadOptions{OrgID: "team+1", MaxBytes: 4})
			if data != nil || err == nil || strings.Contains(err.Error(), "private-fixture") {
				t.Fatal("expected a redacted error without partial data")
			}
		})
	}
}

func TestCreateOnlyConflict(t *testing.T) {
	c := transferClient(t, VolumeCreate, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "private-fixture", http.StatusPreconditionFailed)
	})
	err := c.UploadVolumeFile(context.Background(), "studio", transferKey, []byte("new"), VolumeUploadOptions{OrgID: "team+1", CreateOnly: true})
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != 412 || strings.Contains(err.Error(), "private-fixture") {
		t.Fatal("expected HTTP 412 without the signed URL")
	}
}

type uploadResponseBody struct {
	io.ReadCloser
	closes int
	fail   bool
}

func (body *uploadResponseBody) Close() error {
	body.closes++
	err := body.ReadCloser.Close()
	if body.fail {
		return errors.New("private-fixture")
	}
	return err
}

func TestVolumeUploadRequiresConfirmation(t *testing.T) {
	for _, op := range []VolumeOperation{VolumeUpload, VolumeCreate} {
		for _, tc := range []struct {
			status    int
			failClose bool
			confirmed bool
		}{
			{200, false, true}, {201, false, true}, {204, false, true},
			{202, false, false}, {206, false, false}, {200, true, false},
		} {
			t.Run(fmt.Sprintf("%s/%d/closeError=%t", op, tc.status, tc.failClose), func(t *testing.T) {
				c := transferClient(t, op, func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.status)
				})
				transport := c.httpClient.Transport
				var body *uploadResponseBody
				calls := 0
				c.httpClient.Transport = deadlineTransport(func(r *http.Request) (*http.Response, error) {
					calls++
					resp, err := transport.RoundTrip(r)
					if err == nil && r.Method == http.MethodPut {
						body = &uploadResponseBody{ReadCloser: resp.Body, fail: tc.failClose}
						resp.Body = body
					}
					return resp, err
				})
				err := c.UploadVolumeFile(context.Background(), "studio", transferKey, []byte("new"), VolumeUploadOptions{
					OrgID: "team+1", CreateOnly: op == VolumeCreate,
				})
				if calls != 2 || body == nil || body.closes != 1 {
					t.Fatal("expected one signature, one PUT and one closed response")
				}
				if tc.confirmed {
					if err != nil {
						t.Fatal("expected a confirmed upload")
					}
				} else if err == nil || err.Error() != "runcloud: could not confirm Drive upload" {
					t.Fatal("expected an unconfirmed upload without the signed URL")
				}
			})
		}
	}
}
