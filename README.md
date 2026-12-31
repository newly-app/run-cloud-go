# run.cloud Go SDK

```bash
go get github.com/newly-app/run-cloud-go
export RUN_CLOUD_API_KEY="rc_live_..."
```

```go
package main

import (
	"context"
	"fmt"
	"log"

	runcloud "github.com/newly-app/run-cloud-go"
)

func main() {
	client, err := runcloud.NewClient(runcloud.ClientOptions{})
	if err != nil {
		log.Fatal(err)
	}
	box, err := client.CreateSandbox(context.Background(), runcloud.CreateSandboxOptions{
		Image:  "runcloud/agent-base",
		CPU:    2,
		Memory: 4096,
	})
	if err != nil {
		log.Fatal(err)
	}
	defer box.Destroy(context.Background())

	result, err := box.Exec(context.Background(), "go version", runcloud.ExecOptions{})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Print(result.Stdout)
}
```

The Go package is the native run.cloud API. Provider-shaped compatibility
adapters are published only for languages where the corresponding upstream SDK
defines that API: TypeScript in `@run-cloud/sdk` and Python in `runcloud`.

## Drive

Use `client.ListVolumes(ctx, orgID)` to find a volume. Browse one folder with
`client.ListVolumeFiles` and pass the returned `NextCursor` for each page.
`UploadVolumeFile` and `DownloadVolumeFile` transfer bytes in memory.
`MoveVolumeFile` and `DeleteVolumeFile` require the exact listed ETag.

On a running sandbox, `box.MountDrive` connects a volume at `~/Drive`.
Check `SandboxSharing` first. Everyone using the sandbox can access the mount.
Pass `ReadOnly: true` and a `Subpath` pointer to limit access. The zero options
request write access to the whole volume. Close files and call
`box.CommitDrive(ctx)` before another sandbox calls `box.ReloadDrive(ctx)`.
Before access expires, close files and leave the folder. Use
`box.DetachDrive(ctx)` to confirm writes and disconnect. A normal
`box.Pause(ctx)` checks uploads and disconnects before pausing. After
`box.Resume(ctx)`, call `box.MountDrive` again with the same folder and
permissions. `box.Destroy(ctx)` requests deletion and can also be blocked
by pending uploads. Forcing either action with `DriveLifecycleOptions{ForceDrive: true}`
in `PauseWithOptions` or `DestroyWithOptions` can discard pending writes.

The SDK allows at least 95 seconds for Drive checks, 145 seconds to mount,
260 seconds to pause and 185 seconds to request deletion. It preserves
longer or unlimited HTTP timeouts. An earlier context deadline still applies.
