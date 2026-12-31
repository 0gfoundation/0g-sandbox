package acctbroker

import (
	"context"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appcode"
	"github.com/0gfoundation/0g-sandbox/internal/tee"
)

// CodeReader tells what the machines of an app have started since they booted.
// An error says that it could not be read, never that the code is wrong.
type CodeReader interface {
	RunningCode(ctx context.Context, appID string) (appcode.Running, error)
}

// NewTeeCodeReader asks the scan that the resolver's last lookup used about the
// machines that lookup has verified; it makes a lookup of its own only when
// there is none that still holds.
func NewTeeCodeReader(resolver *teeResolver, now func() time.Time) CodeReader {
	return &teeCodeReader{resolver: resolver, scan: &appcode.Scan{}, now: now}
}

type teeCodeReader struct {
	resolver *teeResolver
	scan     *appcode.Scan
	now      func() time.Time
}

func (c *teeCodeReader) RunningCode(ctx context.Context, appID string) (appcode.Running, error) {
	var id *tee.AppIdentity
	if last, ok := c.resolver.last.Load(appID); ok && last.(*tee.AppIdentity).ExpiresAt.After(c.now()) {
		id = last.(*tee.AppIdentity)
	} else {
		var err error
		if id, err = c.resolver.lookUp(ctx, appID); err != nil {
			return appcode.Running{}, err
		}
	}
	return c.scan.Running(ctx, id.ScanURL, id.ScanPin, appID, id.Nodes)
}
