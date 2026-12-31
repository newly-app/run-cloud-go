package runcloud

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// Volume describes a Drive available to the current identity.
type Volume struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// MountClient is "sshfs" for Linux mounts that require SSHFS and OpenSSH.
	MountClient string `json:"mountClient,omitempty"`
	// A nil policy means the owner has not enabled sandbox mounts.
	SandboxSharing *VolumeSharing `json:"sandboxSharing,omitempty"`
}

// VolumeSharing is the maximum access an owner permits in a trusted sandbox.
type VolumeSharing struct {
	ReadOnly bool    `json:"readOnly"`
	Subpath  *string `json:"subpath"` // nil permits the root
}

type VolumeFile struct {
	Key          string `json:"key"`
	Size         int64  `json:"size"`
	LastModified string `json:"lastModified"`
	ETag         string `json:"etag"`
}

type VolumePage struct {
	Files      []VolumeFile `json:"files"`
	Folders    []string     `json:"folders"`
	NextCursor string       `json:"nextCursor"` // empty on the last page
}

type VolumeListOptions struct {
	OrgID  string
	Prefix string // full folder prefix ending in "/", or empty for the root
	Cursor string // previous page's NextCursor for this folder
}

type VolumeChangeOptions struct {
	OrgID        string
	ExpectedETag string // required, including any quotes returned by ListVolumeFiles
}

type VolumeMountOptions struct {
	OrgID    string
	ReadOnly bool
	Subpath  *string // nil requests the whole volume
}

// DriveLifecycleOptions controls shutdown while a sandbox has Drive mounted.
type DriveLifecycleOptions struct {
	// ForceDrive permits shutdown without confirmation. Pending writes can be lost.
	ForceDrive bool
}

func (o DriveLifecycleOptions) query() string {
	if o.ForceDrive {
		return "?forceDrive=true"
	}
	return ""
}

// VolumeMount is the confirmed scope of a sandbox's ~/Drive.
type VolumeMount struct {
	Path      string
	ExpiresAt time.Time
	ReadOnly  bool
	Subpath   string // empty for the root
}

var (
	volumeIDPattern      = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	volumeSegmentPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,255}$`)
	driveMountPath       = regexp.MustCompile(`^/([A-Za-z0-9_.-]+/)+Drive$`)
)

func volumePath(id, suffix, orgID string, query url.Values) (string, error) {
	p := "/run-cloud/volumes"
	if suffix != "" {
		if !volumeIDPattern.MatchString(id) {
			return "", errors.New("runcloud: invalid volume ID")
		}
		p += "/" + id + suffix
	}
	if orgID != "" {
		if strings.TrimSpace(orgID) != orgID {
			return "", errors.New("runcloud: remove whitespace around the organization ID")
		}
		if query == nil {
			query = url.Values{}
		}
		query.Set("orgId", orgID)
	}
	if len(query) > 0 {
		p += "?" + query.Encode()
	}
	return p, nil
}

func validVolumeFile(key string) bool {
	return len(key) <= 1024 && key != "." && fs.ValidPath(key) &&
		!strings.Contains(key, `\`) && strings.IndexFunc(key, unicode.IsControl) < 0
}

// ListVolumes lists the selected organization's available drives. An empty
// orgID selects the account default.
func (c *Client) ListVolumes(ctx context.Context, orgID string) ([]Volume, error) {
	p, err := volumePath("", "", orgID, nil)
	if err != nil {
		return nil, err
	}
	var payload struct {
		Volumes []Volume `json:"volumes"`
	}
	if err := c.request(ctx, http.MethodGet, p, nil, nil, &payload); err != nil {
		return nil, err
	}
	if payload.Volumes == nil {
		return nil, errors.New("runcloud: missing Drive listing")
	}
	return payload.Volumes, nil
}

// ListVolumeFiles returns one page of direct children in a Drive folder.
func (c *Client) ListVolumeFiles(ctx context.Context, id string, options VolumeListOptions) (VolumePage, error) {
	q := url.Values{}
	if prefix := options.Prefix; prefix != "" {
		key, ok := strings.CutSuffix(prefix, "/")
		if !ok || len(prefix) > 1024 || !validVolumeFile(key) {
			return VolumePage{}, errors.New("runcloud: use a Drive folder prefix ending in /")
		}
		q.Set("prefix", prefix)
	}
	if options.Cursor != "" {
		q.Set("cursor", options.Cursor)
	}
	p, err := volumePath(id, "/files", options.OrgID, q)
	if err != nil {
		return VolumePage{}, err
	}
	var page VolumePage
	if err := c.request(ctx, http.MethodGet, p, nil, nil, &page); err != nil {
		return VolumePage{}, err
	}
	if page.Files == nil || page.Folders == nil || (options.Cursor != "" && page.NextCursor == options.Cursor) {
		return VolumePage{}, errors.New("runcloud: could not continue the Drive listing")
	}
	return page, nil
}

// MoveVolumeFile moves one listed version to an unoccupied destination.
func (c *Client) MoveVolumeFile(ctx context.Context, id, key, destination string, options VolumeChangeOptions) error {
	if !validVolumeFile(destination) || destination == key {
		return errors.New("runcloud: choose a different Drive file destination")
	}
	return c.changeVolumeFile(ctx, id, key, destination, options)
}

// DeleteVolumeFile requests deletion only if the listed version still matches.
func (c *Client) DeleteVolumeFile(ctx context.Context, id, key string, options VolumeChangeOptions) error {
	return c.changeVolumeFile(ctx, id, key, "", options)
}

func (c *Client) changeVolumeFile(ctx context.Context, id, key, destination string, options VolumeChangeOptions) error {
	if !validVolumeFile(key) {
		return errors.New("runcloud: expected a Drive file key")
	}
	tag := options.ExpectedETag
	if tag == "" || tag == "*" || strings.TrimSpace(tag) != tag || len(tag) > 1024 {
		return errors.New("runcloud: use the exact ETag from ListVolumeFiles, including any quotes")
	}
	p, err := volumePath(id, "/change", options.OrgID, nil)
	if err != nil {
		return err
	}
	body := map[string]string{"operation": "delete", "key": key, "etag": tag}
	if destination != "" {
		body["operation"], body["destination"] = "move", destination
	}
	return c.confirmDrive(ctx, p, body, body["operation"])
}

// MountDrive attaches one Drive to a running sandbox. Everyone who can use
// the sandbox can access the mounted files. The zero options request write
// access to the whole volume. Copies can outlive the mount.
func (s *Sandbox) MountDrive(ctx context.Context, id string, options VolumeMountOptions) (VolumeMount, error) {
	p, err := volumePath(id, "/attach", options.OrgID, nil)
	if err != nil {
		return VolumeMount{}, err
	}
	subpath := ""
	body := map[string]any{"sandboxId": s.ID, "readOnly": options.ReadOnly, "subpath": nil}
	if options.Subpath != nil {
		subpath = strings.TrimSuffix(*options.Subpath, "/")
		if len(*options.Subpath) > 1024 || !validVolumeFile(subpath) {
			return VolumeMount{}, errors.New("runcloud: invalid Drive subpath")
		}
		for _, part := range strings.Split(subpath, "/") {
			if !volumeSegmentPattern.MatchString(part) {
				return VolumeMount{}, errors.New("runcloud: invalid Drive subpath")
			}
		}
		body["subpath"] = subpath
	}
	var receipt struct {
		Path      string  `json:"path"`
		ExpiresAt string  `json:"expiresAt"`
		ReadOnly  *bool   `json:"readOnly"`
		Subpath   *string `json:"subpath"`
	}
	wait := (execDefaultTimeoutSeconds + execResponseGraceSeconds) * time.Second
	if err := s.client.withMinimumTimeout(wait).request(ctx, http.MethodPost, p, body, nil, &receipt); err != nil {
		return VolumeMount{}, err
	}
	expires, err := time.Parse(time.RFC3339, receipt.ExpiresAt)
	if err != nil || !strings.HasSuffix(receipt.ExpiresAt, "Z") || !expires.After(time.Now()) ||
		!driveMountPath.MatchString(receipt.Path) || path.Clean(receipt.Path) != receipt.Path {
		return VolumeMount{}, errors.New("runcloud: the server did not confirm a current Drive mount")
	}
	if receipt.ReadOnly == nil || *receipt.ReadOnly != options.ReadOnly || receipt.Subpath == nil || *receipt.Subpath != subpath {
		return VolumeMount{}, errors.New("runcloud: the server did not confirm the requested Drive scope")
	}
	return VolumeMount{Path: receipt.Path, ExpiresAt: expires, ReadOnly: options.ReadOnly, Subpath: subpath}, nil
}

const (
	// A 45-second guest command can wait 30 seconds for admission and
	// 15 seconds for transport. Leave another 5 seconds for the response.
	driveCheckTimeout = (45 + 30 + 15 + 5) * time.Second
	// Shutdown can also wait for a final metrics read after the guest stops.
	shutdownOverhead = driveCheckTimeout + 45*time.Second
)

// CommitDrive waits for pending writes after the sandbox closes its files.
func (s *Sandbox) CommitDrive(ctx context.Context) error {
	return s.driveAction(ctx, "commit")
}

// ReloadDrive refreshes listings after a writer commits its changes.
func (s *Sandbox) ReloadDrive(ctx context.Context) error {
	return s.driveAction(ctx, "reload")
}

// DetachDrive confirms writes and disconnects the running sandbox's Drive.
func (s *Sandbox) DetachDrive(ctx context.Context) error {
	return s.driveAction(ctx, "detach")
}

func (s *Sandbox) driveAction(ctx context.Context, action string) error {
	p := "/run-cloud/sandboxes/" + url.PathEscape(s.ID) + "/drive/" + action
	return s.client.withMinimumTimeout(driveCheckTimeout).confirmDrive(ctx, p, struct{}{}, action)
}

func (c *Client) confirmDrive(ctx context.Context, p string, body any, action string) error {
	var result struct {
		OK bool `json:"ok"`
	}
	if err := c.request(ctx, http.MethodPost, p, body, nil, &result); err != nil {
		return err
	}
	if !result.OK {
		return fmt.Errorf("runcloud: Drive %s was not confirmed", action)
	}
	return nil
}
