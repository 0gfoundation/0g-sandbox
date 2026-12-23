package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/0gfoundation/0g-sandbox/internal/proxy"
	"github.com/0gfoundation/0g-sandbox/internal/registry"
	"github.com/gin-gonic/gin"
	"github.com/google/go-containerregistry/pkg/crane"
	ggcrggistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"go.uber.org/zap"
)

type fakeSnapshotLister struct {
	snaps []daytona.Snapshot
}

func (f *fakeSnapshotLister) ListSnapshots(context.Context) ([]daytona.Snapshot, error) {
	return f.snaps, nil
}

func snapshotRegistry(t *testing.T, wrap func(http.Handler) http.Handler) string {
	t.Helper()
	h := ggcrggistry.New()
	if wrap != nil {
		h = wrap(h)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return strings.Replace(strings.TrimPrefix(srv.URL, "http://"), "127.0.0.1", "localhost", 1)
}

func imageThatStarts(t *testing.T, entrypoint ...string) v1.Image {
	t.Helper()
	img, err := random.Image(64, 1)
	if err == nil {
		img, err = mutate.Config(img, v1.Config{Entrypoint: entrypoint})
	}
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func push(t *testing.T, img v1.Image, ref string) string {
	t.Helper()
	if err := crane.Push(img, ref, crane.Insecure); err != nil {
		t.Fatal(err)
	}
	d, err := img.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return d.String()
}

// snapshotOf is a snapshot as Daytona keeps it: the image, the copy of it that
// the runner starts, and the entrypoint of the image.
func snapshotOf(t *testing.T, host, name string) (daytona.Snapshot, string) {
	t.Helper()
	img := imageThatStarts(t, "/start", name)
	s := daytona.Snapshot{ID: "id-" + name, Name: name, ImageName: host + "/images/" + name + ":1", Ref: host + "/daytona/" + name + ":copy",
		State: "active", CPU: 2, Mem: 4, Disk: 8, Entrypoint: []string{"/start", name}}
	push(t, img, s.Ref)
	return s, push(t, img, s.ImageName)
}

func snapshotRoute(lister *fakeSnapshotLister, set func(*registry.DigestCache[proxy.SnapshotImage])) func(*testing.T) map[string]map[string]any {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	cache := registry.NewDigestCache(func(ctx context.Context, img proxy.SnapshotImage) (string, error) {
		return img.CertifiedHash(ctx, zap.NewNop())
	})
	if set != nil {
		set(cache)
	}
	r.GET("/api/snapshots", snapshotListHandler(lister, cache))
	return func(t *testing.T) map[string]map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/snapshots", nil))
		var list []map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
		byName := map[string]map[string]any{}
		for _, s := range list {
			byName[s["name"].(string)] = s
		}
		return byName
	}
}

func TestTheSnapshotListNamesTheImageThatACertificateNames(t *testing.T) {
	host := snapshotRegistry(t, nil)
	good, digest := snapshotOf(t, host, "good")
	again, againDigest := snapshotOf(t, host, "again")

	moved, _ := snapshotOf(t, host, "moved")
	push(t, imageThatStarts(t, "/start", "moved"), moved.ImageName)
	own, _ := snapshotOf(t, host, "own-entrypoint")
	own.Entrypoint = []string{"/other"}
	busy, _ := snapshotOf(t, host, "busy")
	busy.State = "building"
	built, _ := snapshotOf(t, host, "built")
	built.BuildInfo = &daytona.SnapshotBuildInfo{SnapshotRef: "x"}
	waiting, _ := snapshotOf(t, host, "not-pulled-yet")
	waiting.Ref = ""
	unknown, _ := snapshotOf(t, host, "unknown")
	unknown.ImageName = host + "/images/absent:1"
	uncopied, _ := snapshotOf(t, host, "uncopied")
	uncopied.Ref = host + "/daytona/absent:copy"

	got := snapshotRoute(&fakeSnapshotLister{snaps: []daytona.Snapshot{good, moved, own, busy, built, waiting, unknown, uncopied, again}}, nil)(t)
	if len(got) != 9 {
		t.Fatalf("%d snapshots, want 9", len(got))
	}
	for name, want := range map[string]string{"good": digest, "again": againDigest,
		"moved": "", "own-entrypoint": "", "busy": "", "built": "", "not-pulled-yet": "", "unknown": "", "uncopied": ""} {
		if got[name]["image_hash"] != want {
			t.Errorf("%s: image hash %v, want %q", name, got[name]["image_hash"], want)
		}
	}
	if s := got["good"]; s["id"] != "id-good" || s["imageName"] != good.ImageName || s["state"] != "active" ||
		s["cpu"] != 2.0 || s["mem"] != 4.0 || s["disk"] != 8.0 {
		t.Errorf("the other fields must stay as they are, got %v", s)
	}
}

func TestTheSnapshotListDropsAHashWhenTheTagMoves(t *testing.T) {
	host := snapshotRegistry(t, nil)
	snap, digest := snapshotOf(t, host, "base")
	var now atomic.Int64
	now.Store(1_700_000_000)
	list := snapshotRoute(&fakeSnapshotLister{snaps: []daytona.Snapshot{snap}}, func(c *registry.DigestCache[proxy.SnapshotImage]) {
		c.Now = func() time.Time { return time.Unix(now.Load(), 0) }
	})
	if got := list(t)["base"]["image_hash"]; got != digest {
		t.Fatalf("image hash %v, want %s", got, digest)
	}
	push(t, imageThatStarts(t, "/start", "base"), snap.ImageName)
	now.Add(599)
	if got := list(t)["base"]["image_hash"]; got != digest {
		t.Fatalf("read again before ten minutes were over: %v", got)
	}
	now.Add(1)
	if got := list(t)["base"]["image_hash"]; got != "" {
		t.Fatalf("the list still names %v, but a sealed create is refused now", got)
	}
}

func TestSnapshotListAnswersWithinBudgetWhenTheRegistryHangs(t *testing.T) {
	host := snapshotRegistry(t, func(http.Handler) http.Handler {
		return http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(30 * time.Second):
			case <-r.Context().Done():
			}
		})
	})
	snaps := []daytona.Snapshot{}
	for i := range 40 {
		snaps = append(snaps, daytona.Snapshot{ID: fmt.Sprintf("id-%d", i), Name: fmt.Sprintf("img-%d", i), ImageName: fmt.Sprintf("%s/snap/img-%d:1", host, i), State: "active"})
	}
	start := time.Now()
	got := snapshotRoute(&fakeSnapshotLister{snaps: snaps}, func(c *registry.DigestCache[proxy.SnapshotImage]) { c.MaxWait = 500 * time.Millisecond })(t)
	if took := time.Since(start); took > 2*time.Second || len(got) != 40 {
		t.Fatalf("%d of 40 snapshots after %v", len(got), took)
	}
	for name, s := range got {
		if s["image_hash"] != "" {
			t.Errorf("%s: image hash %v from a registry that says nothing", name, s["image_hash"])
		}
	}
}

func TestManyReadersOfTheSnapshotListReadTheRegistryOnce(t *testing.T) {
	var reads atomic.Int64
	host := snapshotRegistry(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reads.Add(1)
			next.ServeHTTP(w, r)
		})
	})
	snaps := []daytona.Snapshot{}
	for i := range 40 {
		s, _ := snapshotOf(t, host, fmt.Sprintf("img-%d", i))
		snaps = append(snaps, s)
	}
	alone := func() int64 {
		before := reads.Load()
		snapshotRoute(&fakeSnapshotLister{snaps: snaps}, nil)(t)
		return reads.Load() - before
	}()
	list := snapshotRoute(&fakeSnapshotLister{snaps: snaps}, nil)
	before := reads.Load()
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for name, s := range list(t) {
				if s["image_hash"] == "" {
					t.Errorf("%s has no hash", name)
				}
			}
		}()
	}
	wg.Wait()
	if n := reads.Load() - before; n != alone {
		t.Errorf("50 readers at once: %d reads, one alone: %d", n, alone)
	}
	if list(t); reads.Load()-before != alone {
		t.Error("a list that has just been read is read again")
	}
}
