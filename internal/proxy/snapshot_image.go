package proxy

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/0gfoundation/0g-sandbox/internal/registry"
	"go.uber.org/zap"
)

// SnapshotImage is all of a snapshot that decides what a sealed sandbox of it
// runs. It is comparable: a record with another copy or entrypoint is another one.
type SnapshotImage struct {
	image, runRef, entrypoint string
}

// ImageOf is false for a snapshot that no sealed sandbox can be made of.
func ImageOf(s daytona.Snapshot) (SnapshotImage, bool) {
	entrypoint, err := json.Marshal(s.Entrypoint)
	if err != nil || s.State != "active" || s.BuildInfo != nil || s.ImageName == "" {
		return SnapshotImage{}, false
	}
	return SnapshotImage{image: s.ImageName, runRef: s.Ref, entrypoint: string(entrypoint)}, true
}

// CertifiedHash is the image hash in the certificate of a sealed sandbox of the
// snapshot, found the way a sealed create finds it: the runner starts the copy
// that Daytona made with the snapshot, not what the image's tag names today. It
// is empty, without an error, when a sealed create is refused.
func (i SnapshotImage) CertifiedHash(ctx context.Context, log *zap.Logger) (string, error) {
	hash, err := registry.GetDigest(ctx, i.image)
	if err != nil {
		return "", err
	}
	src := sealedSource{image: i.image, runRef: i.runRef}
	if err := json.Unmarshal([]byte(i.entrypoint), &src.entrypoint); err != nil {
		return "", err
	}
	status, err := checkSnapshotRunsImage(ctx, src, hash)
	if status == http.StatusBadRequest {
		log.Warn("a snapshot is listed without an image hash, because sealed creates of it are refused",
			zap.String("image", i.image), zap.String("runs", i.runRef), zap.Error(err))
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return hash, nil
}
