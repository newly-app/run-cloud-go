package runcloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func volumeClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("missing API authorization")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(ClientOptions{APIKey: "fixture", APIURL: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func expectVolumeBody(t *testing.T, r *http.Request, expected map[string]any) {
	t.Helper()
	if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
		t.Errorf("expected JSON POST for %s", r.URL.Path)
	}
	var got map[string]any
	if err := json.NewDecoder(r.Body).Decode(&got); err != nil || !reflect.DeepEqual(expected, got) {
		t.Errorf("%s body = %#v, want %#v (err %v)", r.URL.Path, got, expected, err)
	}
}

func TestVolumeListAndPagination(t *testing.T) {
	const prefix = "clips/café + #/"
	const cursor = "page+1/a=="
	ctx := context.Background()
	c := volumeClient(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != "GET" || q.Get("orgId") != "team+1" {
			t.Errorf("wrong operation or organization: %s %v", r.Method, q)
		}
		switch r.URL.Path {
		case "/run-cloud/volumes":
			fmt.Fprint(w, `{"volumes":[{"id":"studio","name":"Studio","mountClient":"sshfs","sandboxSharing":{"readOnly":true,"subpath":"clips"}},{"id":"root","sandboxSharing":{"readOnly":false,"subpath":null}},{"id":"private"}]}`)
		case "/run-cloud/volumes/studio/files":
			if q.Get("prefix") != prefix {
				t.Errorf("wrong prefix %q", q.Get("prefix"))
			}
			switch q.Get("cursor") {
			case "":
				fmt.Fprintf(w, `{"files":[{"key":"%smix.mp4","size":4294967300,"etag":"\"v2\"","lastModified":"2026-10-01T10:00:00Z"}],"folders":[],"nextCursor":"%s"}`, prefix, cursor)
			case cursor:
				fmt.Fprintf(w, `{"files":[],"folders":["%sfinal/"],"nextCursor":null}`, prefix)
			default:
				t.Error("wrong cursor")
			}
		default:
			t.Error("wrong path")
		}
	})
	volumes, err := c.ListVolumes(ctx, "team+1")
	if err != nil || len(volumes) != 3 {
		t.Fatalf("volumes: %#v, %v", volumes, err)
	}
	sharing := volumes[0].SandboxSharing
	if volumes[0].ID != "studio" || volumes[0].Name != "Studio" || volumes[0].MountClient != "sshfs" ||
		sharing == nil || !sharing.ReadOnly || sharing.Subpath == nil || *sharing.Subpath != "clips" ||
		volumes[1].SandboxSharing == nil || volumes[1].SandboxSharing.Subpath != nil || volumes[2].SandboxSharing != nil {
		t.Fatal("incorrect volume sharing or client")
	}
	opts := VolumeListOptions{OrgID: "team+1", Prefix: prefix}
	page, err := c.ListVolumeFiles(ctx, "studio", opts)
	if err != nil || len(page.Files) != 1 || page.NextCursor != cursor {
		t.Fatalf("page one: %#v, %v", page, err)
	}
	file := page.Files[0]
	if file.Key != prefix+"mix.mp4" || file.Size != 4294967300 || file.ETag != `"v2"` || file.LastModified == "" {
		t.Fatalf("file: %#v", file)
	}
	opts.Cursor = page.NextCursor
	page, err = c.ListVolumeFiles(ctx, "studio", opts)
	if err != nil || len(page.Folders) != 1 || page.Folders[0] != prefix+"final/" || page.NextCursor != "" {
		t.Fatalf("page two: %#v, %v", page, err)
	}
}

func TestCheckedVolumeChanges(t *testing.T) {
	ctx := context.Background()
	const tag = `"v2"`
	const src = "clips/café #1"
	c := volumeClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/run-cloud/volumes/studio/change" || r.URL.Query().Get("orgId") != "team+1" {
			t.Errorf("unexpected URL: %v", r.URL)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || r.Method != "POST" || body["etag"] != tag {
			t.Errorf("invalid checked change: %#v", body)
		}
		switch body["operation"] {
		case "move":
			if body["key"] != src || body["destination"] != "final" {
				t.Error("wrong move")
			}
			fmt.Fprint(w, `{"ok":true}`)
		case "delete":
			if len(body) != 3 {
				t.Error("unexpected delete fields")
			}
			switch body["key"] {
			case "stale":
				w.WriteHeader(409)
				fmt.Fprint(w, `{"error":"File changed"}`)
			case "final":
				fmt.Fprint(w, `{"ok":true}`)
			default:
				fmt.Fprint(w, `{"ok":false}`)
			}
		default:
			t.Error("wrong operation")
		}
	})
	opts := VolumeChangeOptions{OrgID: "team+1", ExpectedETag: tag}
	if err := c.MoveVolumeFile(ctx, "studio", src, "final", opts); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteVolumeFile(ctx, "studio", "final", opts); err != nil {
		t.Fatal(err)
	}
	var apiErr *Error
	if err := c.DeleteVolumeFile(ctx, "studio", "stale", opts); !errors.As(err, &apiErr) || apiErr.Status != 409 {
		t.Fatalf("expected a version conflict, got %v", err)
	}
	if err := c.DeleteVolumeFile(ctx, "studio", "unconfirmed", opts); err == nil {
		t.Fatal("accepted an unconfirmed deletion")
	}
}

func TestSandboxDriveScopeAndLifecycle(t *testing.T) {
	ctx := context.Background()
	folder := "inputs/qa/"
	expires := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	c := volumeClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/run-cloud/volumes/studio/attach" {
			if r.URL.Query().Get("orgId") != "team+1" {
				t.Error("missing organization")
			}
			expectVolumeBody(t, r, map[string]any{"sandboxId": "sb_1", "readOnly": true, "subpath": "inputs/qa"})
			fmt.Fprintf(w, `{"path":"/home/user/Drive","readOnly":true,"subpath":"inputs/qa","expiresAt":%q}`, expires.Format(time.RFC3339))
			return
		}
		expectVolumeBody(t, r, map[string]any{})
		switch r.URL.Path {
		case "/run-cloud/sandboxes/sb_1/drive/commit":
			fmt.Fprint(w, `{"ok":true}`)
		case "/run-cloud/sandboxes/sb_1/drive/reload":
			fmt.Fprint(w, `{"ok":false}`)
		case "/run-cloud/sandboxes/sb_1/drive/detach":
			w.WriteHeader(409)
			fmt.Fprint(w, `{"error":"pending writes"}`)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
	})
	box := &Sandbox{client: c, SandboxRecord: SandboxRecord{ID: "sb_1"}}
	m, err := box.MountDrive(ctx, "studio", VolumeMountOptions{OrgID: "team+1", ReadOnly: true, Subpath: &folder})
	if err != nil || m.Path != "/home/user/Drive" || !m.ReadOnly || m.Subpath != "inputs/qa" || !m.ExpiresAt.Equal(expires) {
		t.Fatalf("mount: %#v, %v", m, err)
	}
	if err := box.CommitDrive(ctx); err != nil {
		t.Fatal(err)
	}
	if err := box.ReloadDrive(ctx); err == nil {
		t.Fatal("unconfirmed reload")
	}
	var apiErr *Error
	if err := box.DetachDrive(ctx); !errors.As(err, &apiErr) || apiErr.Status != 409 {
		t.Fatalf("pending transfer: %v", err)
	}
}

func TestVolumeMountAcknowledgment(t *testing.T) {
	expires := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	for _, tc := range []struct {
		name, path, expiry, scope string
		ok                        bool
	}{
		{"root", "/root/Drive", expires, `"readOnly":false,"subpath":""`, true},
		{"omitted mode", "/root/Drive", expires, `"subpath":""`, false},
		{"changed scope", "/root/Drive", expires, `"readOnly":true,"subpath":"other"`, false},
		{"omitted folder", "/root/Drive", expires, `"readOnly":false`, false},
		{"expired", "/root/Drive", "2020-02-01T00:00:00Z", `"readOnly":false,"subpath":""`, false},
		{"wrong path", "/root/work", expires, `"readOnly":false,"subpath":""`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := volumeClient(t, func(w http.ResponseWriter, r *http.Request) {
				expectVolumeBody(t, r, map[string]any{"sandboxId": "sb", "readOnly": false, "subpath": nil})
				fmt.Fprintf(w, `{"path":%q,"expiresAt":%q,%s}`, tc.path, tc.expiry, tc.scope)
			})
			box := &Sandbox{client: c, SandboxRecord: SandboxRecord{ID: "sb"}}
			if _, err := box.MountDrive(context.Background(), "studio", VolumeMountOptions{}); (err == nil) != tc.ok {
				t.Fatalf("mount error: %v", err)
			}
		})
	}
}

// Capture the outgoing deadline instead of sleeping through a real pause.
type deadlineTransport func(*http.Request) (*http.Response, error)

func (f deadlineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestDriveLifecycleDeadlines(t *testing.T) {
	for _, tc := range []struct {
		name   string
		run    func(*Sandbox, context.Context) error
		budget time.Duration
	}{
		{"commit", (*Sandbox).CommitDrive, 95 * time.Second},
		{"reload", (*Sandbox).ReloadDrive, 95 * time.Second},
		{"detach", (*Sandbox).DetachDrive, 95 * time.Second},
		{"pause", (*Sandbox).Pause, 260 * time.Second},
		{"destroy", (*Sandbox).Destroy, 185 * time.Second},
		{"resume", (*Sandbox).Resume, 60 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var deadline time.Time
			captured := errors.New("deadline captured")
			httpClient := &http.Client{Timeout: 60 * time.Second, Transport: deadlineTransport(func(r *http.Request) (*http.Response, error) {
				deadline, _ = r.Context().Deadline()
				return nil, captured
			})}
			client, err := NewClient(ClientOptions{APIKey: "test", APIURL: "https://example.invalid", HTTPClient: httpClient})
			if err != nil {
				t.Fatal(err)
			}
			box := &Sandbox{client: client, SandboxRecord: SandboxRecord{ID: "sb"}}
			check := func(ctx context.Context, want time.Duration) {
				t.Helper()
				before := time.Now()
				if err := tc.run(box, ctx); !errors.Is(err, captured) {
					t.Fatalf("request failed before transport: %v", err)
				}
				if want == 0 {
					if !deadline.IsZero() {
						t.Fatalf("unlimited client got deadline %v", deadline)
					}
				} else if deadline.Before(before.Add(want)) || deadline.After(time.Now().Add(want)) {
					t.Fatalf("request timeout = %s, want %s", deadline.Sub(before), want)
				}
			}
			check(context.Background(), tc.budget)
			if httpClient.Timeout != 60*time.Second {
				t.Fatal("modified the caller's shared HTTP client")
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			want, _ := ctx.Deadline()
			if err := tc.run(box, ctx); !errors.Is(err, captured) || !deadline.Equal(want) {
				t.Fatalf("caller deadline %v replaced with %v: %v", want, deadline, err)
			}
			httpClient.Timeout = 10 * time.Minute
			check(context.Background(), httpClient.Timeout)
			httpClient.Timeout = 0
			check(context.Background(), 0)
		})
	}
}

func TestDriveShutdownRequiresExplicitForce(t *testing.T) {
	for _, operation := range []string{"pause", "destroy"} {
		t.Run(operation, func(t *testing.T) {
			var calls atomic.Int32
			c := volumeClient(t, func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				want := "/run-cloud/sandboxes/sb_1"
				method := http.MethodDelete
				if operation == "pause" {
					want += "/pause"
					method = http.MethodPost
					expectVolumeBody(t, r, map[string]any{})
				}
				if n == 3 {
					want += "?forceDrive=true"
				}
				if r.Method != method || r.URL.RequestURI() != want {
					t.Errorf("got %s %s, want %s %s", r.Method, r.URL.RequestURI(), method, want)
				}
				if n < 3 {
					w.WriteHeader(http.StatusConflict)
					fmt.Fprint(w, `{"code":"drive_not_ready","error":"pending writes"}`)
				} else if operation == "pause" {
					fmt.Fprint(w, `{"id":"sb_1","state":"paused"}`)
				} else {
					w.WriteHeader(http.StatusNoContent)
				}
			})
			box := &Sandbox{client: c, SandboxRecord: SandboxRecord{ID: "sb_1", State: "running"}}
			normal, withOptions := box.Pause, box.PauseWithOptions
			if operation == "destroy" {
				normal, withOptions = box.Destroy, box.DestroyWithOptions
			}
			ctx := context.Background()
			for i, err := range []error{normal(ctx), withOptions(ctx, DriveLifecycleOptions{})} {
				var apiErr *Error
				if !errors.As(err, &apiErr) || apiErr.Status != 409 || apiErr.Code != "drive_not_ready" {
					t.Fatalf("unexpected default result %d: %v", i, err)
				}
			}
			if calls.Load() != 2 || box.State != "running" {
				t.Fatal("blocked shutdown retried or changed state")
			}
			if err := withOptions(ctx, DriveLifecycleOptions{ForceDrive: true}); err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 3 || (operation == "pause" && box.State != "paused") {
				t.Fatal("shutdown not confirmed")
			}
		})
	}
}

func TestVolumeValidationBeforeRequests(t *testing.T) {
	ctx := context.Background()
	c := volumeClient(t, func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected request"); w.WriteHeader(500) })
	box := &Sandbox{client: c, SandboxRecord: SandboxRecord{ID: "sb"}}
	for _, part := range []string{"", "/", "a//", "/a", "a/.", "a b", strings.Repeat("a", 256)} {
		if _, err := box.MountDrive(ctx, "studio", VolumeMountOptions{Subpath: &part}); err == nil {
			t.Errorf("accepted folder %q", part)
		}
	}
	for _, tag := range []string{"", "*", " bad", "bad ", strings.Repeat("v", 1025)} {
		if err := c.DeleteVolumeFile(ctx, "studio", "clip", VolumeChangeOptions{ExpectedETag: tag}); err == nil {
			t.Error("accepted invalid ETag")
		}
	}
	if _, err := c.ListVolumes(ctx, " team"); err == nil {
		t.Error("accepted malformed org")
	}
	if _, err := c.ListVolumeFiles(ctx, "studio", VolumeListOptions{Prefix: "clip"}); err == nil {
		t.Error("accepted non-folder prefix")
	}
	if _, err := c.ListVolumeFiles(ctx, "Bad ID", VolumeListOptions{}); err == nil {
		t.Error("accepted invalid volume ID")
	}
	if err := c.MoveVolumeFile(ctx, "studio", "clip", "clip", VolumeChangeOptions{ExpectedETag: "v1"}); err == nil {
		t.Error("accepted same path")
	}
	if _, err := c.VolumeURL(ctx, "studio", "a", VolumeURLOptions{Operation: "unsupported"}); err == nil {
		t.Error("accepted unknown URL operation")
	}
}
