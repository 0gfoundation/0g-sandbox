package acctbroker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/tee"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCodeReaderUsesTheLookupThatHolds(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	scan := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"app_id":"prov","now":1000,"nodes":[{"signer":%q,"checked_at":990,"error":null,"in_scope":0,"returned":0,"events":[]}]}`, r.URL.Query().Get("signer"))
	}))
	defer scan.Close()
	sum := sha256.Sum256(scan.Certificate().RawSubjectPublicKeyInfo)
	lookups, answer := 0, error(nil)
	resolver := NewTeeResolver(16602, "0x01")
	resolver.resolve = func(context.Context, uint64, string, string) (*tee.AppIdentity, error) {
		lookups++
		if answer != nil {
			return nil, answer
		}
		return &tee.AppIdentity{Nodes: []string{"0xa", "0xb"}, ScanURL: scan.URL, ScanPin: hex.EncodeToString(sum[:]), ExpiresAt: now.Add(5 * time.Minute)}, nil
	}
	reader := NewTeeCodeReader(resolver, func() time.Time { return now })
	read := func(wantNodes, wantLookups int, wantErr error) {
		t.Helper()
		r, err := reader.RunningCode(context.Background(), "prov")
		if !errors.Is(err, wantErr) || len(r.Nodes) != wantNodes || lookups != wantLookups {
			t.Fatalf("%d nodes, %d lookups, %v", len(r.Nodes), lookups, err)
		}
	}
	if _, _, _, err := resolver.Resolve(context.Background(), "prov"); err != nil {
		t.Fatal(err)
	}
	read(2, 1, nil)
	now = now.Add(5 * time.Minute)
	read(2, 2, nil)
	now = now.Add(5 * time.Minute)
	answer = status.Error(codes.NotFound, "no app")
	read(0, 3, ErrAppNotVerified)
	answer, now = nil, now.Add(-5*time.Minute)
	read(2, 4, nil)
}
