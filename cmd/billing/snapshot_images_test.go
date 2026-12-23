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
	"github.com/0gfoundation/0g-sandbox/internal/registry"
	"github.com/gin-gonic/gin"
	"github.com/google/go-containerregistry/pkg/crane"
	ggcrggistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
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

func pushImage(t *testing.T, ref string) string {
	t.Helper()
	img := randomImage(t)
	if err := crane.Push(img, ref, crane.Insecure); err != nil {
		t.Fatal(err)
	}
	d, err := img.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return d.String()
}

func randomImage(t *testing.T) v1.Image {
	t.Helper()
	img, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func serveSnapshots(t *testing.T, lister *fakeSnapshotLister) []map[string]any {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	cache := registry.NewDigestCache()
	cache.PerReadTimeout = 200 * time.Millisecond
	cache.MaxWait = 500 * time.Millisecond
	r.GET("/api/snapshots", snapshotListHandler(lister, cache))
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/snapshots", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var out []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSnapshotListGivesTheCertificateDigest(t *testing.T) {
	host := snapshotRegistry(t, nil)
	digest := pushImage(t, host+"/snap/base:1")
	lister := &fakeSnapshotLister{snaps: []daytona.Snapshot{
		{ID: "id-1", Name: "base", ImageName: host + "/snap/base:1", Ref: host + "/daytona/d-x:1", State: "active", CPU: 2, Mem: 4, Disk: 8, Entrypoint: []string{"sh"}},
	}}
	out := serveSnapshots(t, lister)
	if len(out) != 1 {
		t.Fatalf("one snapshot, got %d", len(out))
	}
	if got := out[0]["image_hash"]; got != digest {
		t.Errorf("image_hash must be the digest a sealed create's certificate names, got %v want %s", got, digest)
	}
	certDigest, err := registry.GetDigest(context.Background(), host+"/snap/base:1")
	if err != nil {
		t.Fatal(err)
	}
	if certDigest != digest {
		t.Errorf("the certificate digest of the same snapshot is %s", certDigest)
	}
	if out[0]["id"] != "id-1" || out[0]["name"] != "base" || out[0]["imageName"] != host+"/snap/base:1" ||
		out[0]["state"] != "active" || out[0]["cpu"] != float64(2) || out[0]["mem"] != float64(4) || out[0]["disk"] != float64(8) {
		t.Errorf("the other fields must stay as they are, got %v", out[0])
	}
}

func TestSnapshotListImageHashEmptyWhenNotAllowed(t *testing.T) {
	host := snapshotRegistry(t, nil)
	pushImage(t, host+"/snap/ok:1")
	pushImage(t, host+"/snap/built:1")
	lister := &fakeSnapshotLister{snaps: []daytona.Snapshot{
		{ID: "id-1", Name: "ok", ImageName: host + "/snap/ok:1", State: "active"},
		{ID: "id-2", Name: "busy", ImageName: host + "/snap/ok:1", State: "building"},
		{ID: "id-3", Name: "docker", ImageName: host + "/snap/built:1", State: "active", BuildInfo: &daytona.SnapshotBuildInfo{SnapshotRef: "x"}},
		{ID: "id-4", Name: "unknown", ImageName: host + "/snap/absent:1", State: "active"},
	}}
	out := serveSnapshots(t, lister)
	byID := map[string]map[string]any{}
	for _, m := range out {
		byID[m["id"].(string)] = m
	}
	if byID["id-1"]["image_hash"] == "" {
		t.Error("an active snapshot's image_hash must be there")
	}
	for _, id := range []string{"id-2", "id-3", "id-4"} {
		if byID[id]["image_hash"] != "" {
			t.Errorf("%s must have an empty image_hash, got %v", id, byID[id]["image_hash"])
		}
	}
}

func TestSnapshotListAnswersWithinBudgetWhenTheRegistryHangs(t *testing.T) {
	host := snapshotRegistry(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/manifests/") && strings.Contains(r.URL.Path, "slow") {
				time.Sleep(2 * time.Second)
			}
			next.ServeHTTP(w, r)
		})
	})
	for i := 1; i <= 39; i++ {
		pushImage(t, fmt.Sprintf("%s/snap/img-%d:1", host, i))
	}
	pushImage(t, host+"/snap/slow:1")
	snaps := []daytona.Snapshot{{ID: "slow", Name: "slow", ImageName: host + "/snap/slow:1", State: "active"}}
	for i := 1; i <= 39; i++ {
		snaps = append(snaps, daytona.Snapshot{ID: fmt.Sprintf("id-%d", i), Name: fmt.Sprintf("img-%d", i), ImageName: fmt.Sprintf("%s/snap/img-%d:1", host, i), State: "active"})
	}
	lister := &fakeSnapshotLister{snaps: snaps}
	start := time.Now()
	out := serveSnapshots(t, lister)
	elapsed := time.Since(start)
	if elapsed > 5*time.Second {
		t.Fatalf("40 snapshots must answer within 5 s when the registry hangs, took %v", elapsed)
	}
	empty, present := 0, 0
	for _, m := range out {
		if m["image_hash"] == "" {
			empty++
		} else {
			present++
		}
	}
	if empty == 0 {
		t.Error("the hanging image's hash must be empty")
	}
	if present == 0 {
		t.Error("the other digests must be there")
	}
}

func TestSnapshotListCountsRegistryReads(t *testing.T) {
	var reads atomic.Int64
	hangingHost := snapshotRegistry(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reads.Add(1)
			next.ServeHTTP(w, r)
		})
	})
	snaps := []daytona.Snapshot{}
	for i := 1; i <= 40; i++ {
		ref := fmt.Sprintf("%s/snap/img-%d:1", hangingHost, i)
		pushImage(t, ref)
		snaps = append(snaps, daytona.Snapshot{ID: fmt.Sprintf("id-%d", i), Name: fmt.Sprintf("n-%d", i), ImageName: ref, State: "active"})
	}
	lister := &fakeSnapshotLister{snaps: snaps}
	gin.SetMode(gin.TestMode)
	r := gin.New()
	cache := registry.NewDigestCache()
	cache.PerReadTimeout = 2 * time.Second
	cache.MaxWait = 4 * time.Second
	r.GET("/api/snapshots", snapshotListHandler(lister, cache))
	get := func() []map[string]any {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/snapshots", nil))
		var out []map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	cold := reads.Load()
	get()
	if reads.Load()-cold < 40 {
		t.Errorf("a cold answer reads the registry, got %d reads", reads.Load()-cold)
	}
	warmStart := reads.Load()
	get()
	if reads.Load() != warmStart {
		t.Errorf("a warm answer reads nothing, got %d reads", reads.Load()-warmStart)
	}
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() { defer wg.Done(); get() }()
	}
	wg.Wait()
	if reads.Load()-warmStart > 40 {
		t.Errorf("50 requests at once read the registry once per image, got %d extra reads", reads.Load()-warmStart)
	}
}
