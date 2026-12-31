// Command fakes stands in for everything around the two real programs in the
// production-mode run (test/prodmode): one tapp socket per app, a chain RPC
// that answers the registry and settlement views, a Daytona API, and a control
// endpoint. The programs under test run without MOCK_TEE.
//
// The tapp fake follows docs/APP_IDENTITY.md of 0g-tapp: another app sees an
// app's signer only after that app called GetAppSigner, and sees the app at all
// only after it called GetAppTlsCert.
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/0gfoundation/0g-sandbox/internal/tee/tapp_service"
	"github.com/0gfoundation/0g-sandbox/test/prodmode/code"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/types/known/emptypb"
)

type app struct {
	id           string
	node         *ecdsa.PrivateKey
	kms          *ecdsa.PrivateKey
	certPEM      string
	keyPEM       string
	spki         string
	registeredAt uint64

	mu          sync.Mutex
	signerTaken bool
	tlsTaken    bool
}

type world struct {
	owner    common.Address
	registry common.Address
	apps     map[string]*app
	lease    time.Duration
	mu       sync.Mutex
	scanDown bool
	lookups  int
	scanURL  string
	scanTLS  *app
	owners   map[string]common.Address
	starts   []measured
	reads    int
}

// measured is one start in the log of the one machine that runs everything here.
type measured struct {
	op, app, code, result string
	proven                bool
	at                    int64
}

func (w *world) ownerOf(appID string) common.Address {
	w.mu.Lock()
	defer w.mu.Unlock()
	if o, ok := w.owners[appID]; ok {
		return o
	}
	return w.owner
}

func (w *world) reboot(release string) {
	now := time.Now().Unix()
	w.starts = []measured{{"start_app", "tapp-monitor", "monitor 1", "success", true, now - 60}, {"start_app", "prov-app", release, "success", true, now - 30}}
}

// serveScan is the part of 0G scan that the broker reads: what a machine has started since it booted.
func (w *world) serveScan(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reads++
	if w.scanDown {
		http.Error(rw, "scan is down", http.StatusServiceUnavailable)
		return
	}
	q, target := r.URL.Query(), w.apps[r.PathValue("app")]
	if target == nil || !strings.EqualFold(q.Get("signer"), crypto.PubkeyToAddress(target.node.PublicKey).Hex()) || q.Get("scope") != "all" {
		http.Error(rw, "no such node", http.StatusNotFound)
		return
	}
	events := []any{}
	for i, s := range w.starts {
		if s.op != q.Get("operation") {
			continue
		}
		rel := code.Release(s.code)
		events = append(events, map[string]any{"index": i, "operation": s.op, "digest_matches": s.proven, "payload": map[string]any{
			"app_id": s.app, "result": s.result, "timestamp": s.at, "compose_hash": rel.ComposeHash, "image_hash": rel.Images, "volumes_hash": code.Measured(s.code)}})
	}
	now := time.Now().Unix()
	json.NewEncoder(rw).Encode(map[string]any{"app_id": r.PathValue("app"), "scope": "all", "now": now, "nodes": []any{map[string]any{ //nolint:errcheck
		"signer": strings.ToLower(q.Get("signer")), "checked_at": now - 20, "error": nil, "trace_total": len(w.starts), "in_scope": len(events), "returned": len(events), "events": events}}})
}

func must[T any](v T, err error) T {
	if err != nil {
		log.Fatal(err)
	}
	return v
}

func detKey(label string) *ecdsa.PrivateKey {
	h := sha256.Sum256([]byte("prodmode|" + label))
	return must(crypto.ToECDSA(h[:]))
}

// scanTLSKey is the same in every run: the provider's SCAN_PUBLIC_KEY in docker-compose.yml names it.
func scanTLSKey() *ecdsa.PrivateKey {
	d := sha256.Sum256([]byte("prodmode scan tls"))
	key := &ecdsa.PrivateKey{D: new(big.Int).SetBytes(d[:])}
	key.Curve = elliptic.P256()
	key.X, key.Y = key.Curve.ScalarBaseMult(d[:])
	return key
}

func newApp(id string, registeredAt uint64) *app {
	priv := must(ecdsa.GenerateKey(elliptic.P256(), rand.Reader))
	if id == "scan" {
		priv = scanTLSKey()
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: id}, DNSNames: []string{id},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der := must(x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv))
	spki := sha256.Sum256(must(x509.MarshalPKIXPublicKey(&priv.PublicKey)))
	return &app{
		id: id, node: detKey(id + "|node"), kms: detKey(id + "|kms"), registeredAt: registeredAt,
		certPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		keyPEM:  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: must(x509.MarshalPKCS8PrivateKey(priv))})),
		spki:    hex.EncodeToString(spki[:]),
	}
}

type tapp struct {
	tapp_service.UnimplementedTappServiceServer
	w   *world
	own *app
}

func (t *tapp) GetAppSecretKey(_ context.Context, r *tapp_service.GetAppSecretKeyRequest) (*tapp_service.GetAppSecretKeyResponse, error) {
	if r.AppId != t.own.id {
		return nil, status.Errorf(codes.NotFound, "app %q is not running here", r.AppId)
	}
	return &tapp_service.GetAppSecretKeyResponse{
		Success: true, PrivateKey: crypto.FromECDSA(t.own.node), PublicKey: crypto.FromECDSAPub(&t.own.node.PublicKey),
		EthAddress: crypto.PubkeyToAddress(t.own.node.PublicKey).Bytes(),
	}, nil
}

func (t *tapp) GetAppSigner(_ context.Context, r *tapp_service.GetAppSignerRequest) (*tapp_service.GetAppSignerResponse, error) {
	if r.AppId != t.own.id {
		return nil, status.Errorf(codes.NotFound, "app %q is not running here", r.AppId)
	}
	t.own.mu.Lock()
	t.own.signerTaken = true
	t.own.mu.Unlock()
	commitment := make([]byte, 32)
	commitment[31] = 1
	return &tapp_service.GetAppSignerResponse{
		Success: true, Secret: crypto.FromECDSA(t.own.kms), PublicKey: crypto.CompressPubkey(&t.own.kms.PublicKey),
		EthAddress: crypto.PubkeyToAddress(t.own.kms.PublicKey).Bytes(), KeySource: "kms", Derivation: "raw-scalar-v1",
		CommitmentScheme: "poseidon-bn254-4-v1", Commitment: commitment, MeasuredInEvidence: true,
	}, nil
}

func (t *tapp) GetAppTlsCert(_ context.Context, r *tapp_service.GetAppTlsCertRequest) (*tapp_service.GetAppTlsCertResponse, error) {
	if r.AppId != t.own.id {
		return nil, status.Errorf(codes.NotFound, "app %q is not running here", r.AppId)
	}
	t.own.mu.Lock()
	t.own.tlsTaken = true
	t.own.mu.Unlock()
	return &tapp_service.GetAppTlsCertResponse{
		Success: true, KeyPem: t.own.keyPEM, CertPem: t.own.certPEM, Issuer: "self-signed",
		PublicKeySha256: t.own.spki, KeySource: "kms",
	}, nil
}

func (t *tapp) ResolveAppIdentity(_ context.Context, r *tapp_service.ResolveAppIdentityRequest) (*tapp_service.ResolveAppIdentityResponse, error) {
	t.w.mu.Lock()
	down := t.w.scanDown
	t.w.lookups++
	t.w.mu.Unlock()
	if down {
		return nil, status.Error(codes.Unavailable, "scan unavailable")
	}
	target, ok := t.w.apps[r.AppId]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "app %q has no current node", r.AppId)
	}
	target.mu.Lock()
	defer target.mu.Unlock()
	if !target.tlsTaken {
		return nil, status.Errorf(codes.Unavailable, "app %q has not acquired its TLS identity yet", r.AppId)
	}
	now := time.Now()
	node := &tapp_service.ResolvedAppNodeIdentity{
		NodeSigner: strings.ToLower(crypto.PubkeyToAddress(target.node.PublicKey).Hex()), TeeUrl: "https://node.example:50052",
		TlsSpkiSha256: "0x" + target.spki, CheckedAt: now.Unix(), ExpiresAt: now.Add(t.w.lease).Unix(),
		TcbStatus: "UpToDate", ImageEnv: "prod",
	}
	if target.signerTaken {
		node.AppSigner = strings.ToLower(crypto.PubkeyToAddress(target.kms.PublicKey).Hex())
	}
	return &tapp_service.ResolveAppIdentityResponse{
		Success: true, ChainId: r.ChainId, RegistryAddress: strings.ToLower(r.RegistryAddress), AppId: r.AppId,
		Nodes: []*tapp_service.ResolvedAppNodeIdentity{node}, ScannedToBlock: 1, ResolvedAt: now.Unix(),
		RegisteredAt: target.registeredAt, ScanUrl: t.w.scanURL, ScanPublicKey: "0x" + t.w.scanTLS.spki,
	}, nil
}

func (w *world) serveTapp(own *app, socket string, mode os.FileMode) {
	os.MkdirAll(filepath.Dir(socket), 0o755) //nolint:errcheck
	os.Remove(socket)                        //nolint:errcheck
	lis := must(net.Listen("unix", socket))
	if err := os.Chmod(socket, mode); err != nil {
		log.Fatal(err)
	}
	s := grpc.NewServer()
	tapp_service.RegisterTappServiceServer(s, &tapp{w: w, own: own})
	log.Printf("tapp for %s on %s (%o)", own.id, socket, mode)
	log.Fatal(s.Serve(lis))
}

// serveOrderer is the node of the app that orders for users: over TCP, with the
// one call (its own TLS key) that the generated code here does not know yet.
func (w *world) serveOrderer(own *app, address string) {
	s := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		method, _ := grpc.MethodFromServerStream(stream)
		if !strings.HasSuffix(method, "/GetAppCsr") {
			return status.Error(codes.Unimplemented, method)
		}
		if err := stream.RecvMsg(&emptypb.Empty{}); err != nil {
			return err
		}
		answer := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 1)
		answer = protowire.AppendString(protowire.AppendTag(answer, 4, protowire.BytesType), own.spki)
		out := &emptypb.Empty{}
		out.ProtoReflect().SetUnknown(answer)
		return stream.SendMsg(out)
	}))
	tapp_service.RegisterTappServiceServer(s, &tapp{w: w, own: own})
	log.Printf("tapp for %s on %s", own.id, address)
	log.Fatal(s.Serve(must(net.Listen("tcp", address))))
}

type rpcRequest struct {
	ID     json.RawMessage   `json:"id"`
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
}

func (w *world) chainRPC(chainID int64, tappABI, serveABI abi.ABI) http.HandlerFunc {
	answer := func(req rpcRequest) (any, error) {
		switch req.Method {
		case "eth_chainId":
			return fmt.Sprintf("0x%x", chainID), nil
		case "net_version":
			return strconv.FormatInt(chainID, 10), nil
		case "eth_getBalance":
			return "0xde0b6b3a7640000", nil
		case "eth_gasPrice", "eth_maxPriorityFeePerGas":
			return "0x3b9aca00", nil
		case "eth_blockNumber":
			return fmt.Sprintf("0x%x", time.Now().Unix()), nil
		case "eth_getBlockByNumber":
			var tag string
			json.Unmarshal(req.Params[0], &tag) //nolint:errcheck
			number, err := strconv.ParseInt(strings.TrimPrefix(tag, "0x"), 16, 64)
			if err != nil {
				number = time.Now().Unix()
			}
			return &types.Header{Number: big.NewInt(number), Time: uint64(number), Difficulty: new(big.Int),
				GasLimit: 30_000_000, BaseFee: big.NewInt(1)}, nil
		case "eth_getCode":
			return "0x01", nil
		case "eth_getTransactionCount":
			return "0x0", nil
		case "eth_getLogs":
			return []any{}, nil
		case "eth_call":
			var call struct {
				Data  string `json:"data"`
				Input string `json:"input"`
			}
			if err := json.Unmarshal(req.Params[0], &call); err != nil {
				return nil, err
			}
			raw := call.Input
			if raw == "" {
				raw = call.Data
			}
			data := common.FromHex(raw)
			if len(data) < 4 {
				return nil, fmt.Errorf("no selector")
			}
			for _, a := range []abi.ABI{tappABI, serveABI} {
				m, err := a.MethodById(data[:4])
				if err != nil {
					continue
				}
				args, err := m.Inputs.Unpack(data[4:])
				if err != nil {
					return nil, err
				}
				out, err := w.view(m, args)
				if err != nil {
					return nil, err
				}
				return "0x" + hex.EncodeToString(out), nil
			}
			return nil, fmt.Errorf("unknown selector 0x%x", data[:4])
		}
		return nil, fmt.Errorf("method %s is not served", req.Method)
	}
	return func(rw http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		one := func(req rpcRequest) map[string]any {
			res, err := answer(req)
			if err != nil {
				return map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32000, "message": err.Error()}}
			}
			return map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res}
		}
		rw.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(strings.TrimSpace(string(body)), "[") {
			var reqs []rpcRequest
			json.Unmarshal(body, &reqs) //nolint:errcheck
			out := make([]map[string]any, 0, len(reqs))
			for _, q := range reqs {
				out = append(out, one(q))
			}
			json.NewEncoder(rw).Encode(out) //nolint:errcheck
			return
		}
		var q rpcRequest
		json.Unmarshal(body, &q)           //nolint:errcheck
		json.NewEncoder(rw).Encode(one(q)) //nolint:errcheck
	}
}

func (w *world) view(m *abi.Method, args []any) ([]byte, error) {
	switch m.Name {
	case "getAppInfo":
		type appInfo struct {
			ComposeHash  []byte
			VolumesHash  []byte
			ImageHashes  [][]byte
			Owner        common.Address
			RegisteredAt *big.Int
		}
		info := appInfo{ComposeHash: []byte{}, VolumesHash: []byte{}, ImageHashes: [][]byte{}, RegisteredAt: new(big.Int)}
		if a, ok := w.apps[args[0].(string)]; ok {
			info.Owner, info.RegisteredAt = w.ownerOf(a.id), new(big.Int).SetUint64(a.registeredAt)
		}
		return m.Outputs.Pack(info)
	case "getNode":
		type node struct {
			TeeUrl      string
			AddedAt     *big.Int
			StakeAmount *big.Int
		}
		n := node{AddedAt: new(big.Int), StakeAmount: new(big.Int)}
		if a, ok := w.apps[args[0].(string)]; ok && args[1].(common.Address) == crypto.PubkeyToAddress(a.node.PublicKey) {
			n.TeeUrl, n.AddedAt = "https://node.example:50052", big.NewInt(1)
		}
		return m.Outputs.Pack(n)
	case "getNodeList":
		list := []common.Address{}
		if a, ok := w.apps[args[0].(string)]; ok {
			list = append(list, crypto.PubkeyToAddress(a.node.PublicKey))
		}
		return m.Outputs.Pack(list)
	case "isAcknowledged", "isTEEAcknowledged":
		return m.Outputs.Pack(true)
	case "tappRegistry":
		return m.Outputs.Pack(w.registry)
	case "services", "kmsBindings", "isActiveProvider", "serviceExists":
		var bound *app
		for _, a := range w.apps {
			if crypto.PubkeyToAddress(a.kms.PublicKey) == args[0].(common.Address) {
				bound = a
			}
		}
		if bound == nil {
			break
		}
		switch m.Name {
		case "services":
			return m.Outputs.Pack("https://provider.example", bound.id, new(big.Int), new(big.Int), new(big.Int))
		case "kmsBindings":
			return m.Outputs.Pack(new(big.Int).SetUint64(bound.registeredAt), crypto.Keccak256Hash([]byte(bound.id)))
		}
		return m.Outputs.Pack(true)
	}
	zero := make([]any, 0, len(m.Outputs))
	for _, o := range m.Outputs {
		switch o.Type.T {
		case abi.UintTy:
			zero = append(zero, new(big.Int))
		case abi.StringTy:
			zero = append(zero, "")
		case abi.AddressTy:
			zero = append(zero, w.owner)
		case abi.BoolTy:
			zero = append(zero, false)
		case abi.FixedBytesTy:
			zero = append(zero, [32]byte{})
		case abi.SliceTy:
			zero = append(zero, []*big.Int{})
		default:
			return nil, fmt.Errorf("view %s is not served", m.Name)
		}
	}
	return m.Outputs.Pack(zero...)
}

type box struct {
	daytona.Sandbox
	Env         map[string]string `json:"env"`
	Public      bool              `json:"public"`
	PublicPorts []int             `json:"publicPorts"`
}

const (
	imageRef  = "registry:6000/agentdna/base:1"
	runnerRef = "registry:6000/daytona/daytona-base:daytona"
)

var imageEntrypoint = []string{"/sealed-entrypoint"}

// serveRegistry is the node's internal registry (host "registry" in the
// network) holding the snapshot's image and the runner's copy of it.
func serveRegistry() {
	go func() { log.Fatal(http.ListenAndServe(":6000", registry.New())) }()
	img := must(random.Image(1024, 2))
	cfg := must(img.ConfigFile()).DeepCopy()
	cfg.OS, cfg.Architecture, cfg.Config.Entrypoint = "linux", "amd64", imageEntrypoint
	img = must(mutate.ConfigFile(img, cfg))
	for _, ref := range []string{imageRef, runnerRef} {
		local := strings.Replace(ref, "registry:", "localhost:", 1)
		var err error
		for range 20 {
			if err = crane.Push(img, local, crane.Insecure); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err != nil {
			log.Fatal(err)
		}
	}
}

type daytonaFake struct {
	mu       sync.Mutex
	seq      int
	boxes    map[string]*box
	creates  []json.RawMessage
	requests map[string]int
	delay    time.Duration
	dies     bool
}

func (d *daytonaFake) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.requests[r.Method+" "+r.URL.Path]++
	reply := func(code int, v any) {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(code)
		if v != nil {
			json.NewEncoder(rw).Encode(v) //nolint:errcheck
		}
	}
	snaps := []daytona.Snapshot{
		{ID: "s1", Name: "agentdna-base", ImageName: imageRef, Ref: runnerRef, State: "active", CPU: 2, Mem: 4, Disk: 10,
			Entrypoint: imageEntrypoint},
		{ID: "s2", Name: "old", ImageName: "registry:6000/agentdna/old:1", State: "inactive", CPU: 1, Mem: 1, Disk: 5},
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.URL.Path == "/api/snapshots" && r.Method == http.MethodGet:
		reply(200, map[string]any{"items": snaps, "total": len(snaps), "page": 1, "totalPages": 1})
	case strings.HasPrefix(r.URL.Path, "/api/snapshots/") && r.Method == http.MethodGet:
		for _, s := range snaps {
			if s.ID == parts[2] || s.Name == parts[2] {
				reply(200, s)
				return
			}
		}
		reply(404, map[string]any{"message": "not found"})
	case r.URL.Path == "/api/sandbox" && r.Method == http.MethodGet:
		items := []*box{}
		for _, b := range d.boxes {
			items = append(items, b)
		}
		reply(200, map[string]any{"items": items, "nextCursor": ""})
	case r.URL.Path == "/api/sandbox" && r.Method == http.MethodPost:
		raw, _ := io.ReadAll(r.Body)
		var in struct {
			Snapshot string            `json:"snapshot"`
			Name     string            `json:"name"`
			Labels   map[string]string `json:"labels"`
			Env      map[string]string `json:"env"`
			Public   bool              `json:"public"`
			Ports    []int             `json:"publicPorts"`
		}
		json.Unmarshal(raw, &in) //nolint:errcheck
		d.creates = append(d.creates, append(json.RawMessage(nil), raw...))
		for _, s := range snaps {
			if (s.Name == in.Snapshot || s.ID == in.Snapshot) && s.State == "active" {
				d.seq++
				b := &box{Sandbox: daytona.Sandbox{ID: fmt.Sprintf("sbx-%d-%d", os.Getpid(), d.seq), Name: in.Name, State: "started",
					Labels: in.Labels, CPU: s.CPU, Memory: s.Mem, Disk: s.Disk, Snapshot: s.Name}, Env: in.Env, Public: in.Public, PublicPorts: in.Ports}
				d.boxes[b.ID] = b
				if d.dies {
					b.State = "error"
					reply(400, map[string]any{"statusCode": 400, "message": "Sandbox failed to start: container exited"})
					return
				}
				if wait := d.delay; wait > 0 {
					b.State = "creating"
					d.mu.Unlock()
					time.Sleep(wait)
					d.mu.Lock()
					b.State = "started"
				}
				reply(200, b)
				return
			}
		}
		reply(400, map[string]any{"message": "snapshot not found"})
	case len(parts) >= 3 && parts[0] == "api" && parts[1] == "sandbox":
		b, ok := d.boxes[parts[2]]
		if !ok {
			reply(404, map[string]any{"message": "sandbox not found"})
			return
		}
		switch {
		case len(parts) == 3 && r.Method == http.MethodGet:
			reply(200, b)
		case len(parts) == 3 && r.Method == http.MethodDelete:
			delete(d.boxes, parts[2])
			reply(200, b)
		case len(parts) == 4 && r.Method == http.MethodPost:
			switch parts[3] {
			case "start":
				b.State = "started"
			case "stop":
				b.State = "stopped"
			case "archive":
				b.State = "archived"
			}
			reply(200, b)
		default:
			reply(404, map[string]any{"message": "no such route"})
		}
	default:
		reply(404, map[string]any{"message": "no such route"})
	}
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func main() {
	chainID := must(strconv.ParseInt(envOr("CHAIN_ID", "16602"), 10, 64))
	leaseSecs := must(strconv.Atoi(envOr("LEASE_SECS", "300")))
	mode := os.FileMode(must(strconv.ParseUint(envOr("SOCKET_MODE", "0660"), 8, 32)))
	provider, broker := envOr("PROVIDER_APP", "prov-app"), envOr("BROKER_APP", "broker-app")
	w := &world{
		owner: crypto.PubkeyToAddress(detKey("owner").PublicKey), registry: common.HexToAddress(envOr("TAPP_REGISTRY", "0xa1")), lease: time.Duration(leaseSecs) * time.Second,
		apps:    map[string]*app{provider: newApp(provider, 1700000001), broker: newApp(broker, 1700000002)},
		scanURL: envOr("SCAN_URL", "https://127.0.0.1:9443/testnet"), scanTLS: newApp("scan", 0), owners: map[string]common.Address{},
	}
	// An app that runs elsewhere and orders for users: the driver holds its key.
	orderer := newApp(envOr("ORDERER_APP", "dna-app"), 1700000003)
	orderer.signerTaken, orderer.tlsTaken = true, true
	w.apps[orderer.id] = orderer
	w.reboot("release 1")
	tappABI := must(abi.JSON(strings.NewReader(string(must(os.ReadFile(envOr("ABI_DIR", "/abi") + "/TappRegistry.json"))))))
	serveABI := must(abi.JSON(strings.NewReader(string(must(os.ReadFile(envOr("ABI_DIR", "/abi") + "/SandboxServing.json"))))))
	go w.serveTapp(w.apps[provider], envOr("PROVIDER_SOCKET", "/run/provider/tapp.sock"), mode)
	go w.serveTapp(w.apps[broker], envOr("BROKER_SOCKET", "/run/broker/tapp.sock"), mode)
	go w.serveOrderer(orderer, ":50051")
	go func() { log.Fatal(http.ListenAndServe(":8545", w.chainRPC(chainID, tappABI, serveABI))) }()
	go func() {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /testnet/api/apps/{app}/events", w.serveScan)
		cert := must(tls.X509KeyPair([]byte(w.scanTLS.certPEM), []byte(w.scanTLS.keyPEM)))
		log.Fatal((&http.Server{Addr: ":9443", Handler: mux, TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}}).ListenAndServeTLS("", ""))
	}()
	serveRegistry()
	dt := &daytonaFake{boxes: map[string]*box{}, requests: map[string]int{}}
	go func() { log.Fatal(http.ListenAndServe(":3000", dt)) }()

	ctl := http.NewServeMux()
	ctl.HandleFunc("GET /state", func(rw http.ResponseWriter, _ *http.Request) {
		type appView struct {
			Node, Signer, SPKI    string
			SignerTaken, TLSTaken bool
		}
		apps := map[string]appView{}
		for id, a := range w.apps {
			a.mu.Lock()
			apps[id] = appView{Node: strings.ToLower(crypto.PubkeyToAddress(a.node.PublicKey).Hex()),
				Signer: strings.ToLower(crypto.PubkeyToAddress(a.kms.PublicKey).Hex()), SPKI: a.spki,
				SignerTaken: a.signerTaken, TLSTaken: a.tlsTaken}
			a.mu.Unlock()
		}
		dt.mu.Lock()
		defer dt.mu.Unlock()
		w.mu.Lock()
		defer w.mu.Unlock()
		json.NewEncoder(rw).Encode(map[string]any{"apps": apps, "sandboxes": dt.boxes, "creates": dt.creates, //nolint:errcheck
			"requests": dt.requests, "scan_down": w.scanDown, "lookups": w.lookups, "scan_reads": w.reads, "scan_url": w.scanURL, "scan_pin": w.scanTLS.spki})
	})
	ctl.HandleFunc("POST /scan", func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		w.scanDown = r.URL.Query().Get("down") == "1"
		w.mu.Unlock()
		log.Printf("scan down = %v", r.URL.Query().Get("down") == "1")
	})
	ctl.HandleFunc("POST /code", func(rw http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		w.mu.Lock()
		defer w.mu.Unlock()
		if q.Get("reboot") == "1" {
			w.reboot(q.Get("code"))
		} else {
			w.starts = append(w.starts, measured{op: q.Get("op"), app: q.Get("app"), code: q.Get("code"), result: q.Get("result"), proven: q.Get("proven") != "0", at: time.Now().Unix()})
		}
		log.Printf("the machine has started %v", w.starts)
	})
	ctl.HandleFunc("POST /owner", func(rw http.ResponseWriter, r *http.Request) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.owners[r.URL.Query().Get("app")] = crypto.PubkeyToAddress(detKey(r.URL.Query().Get("is")).PublicKey)
		log.Printf("owners %v", w.owners)
	})
	ctl.HandleFunc("POST /create", func(rw http.ResponseWriter, r *http.Request) {
		wait, err := time.ParseDuration(r.URL.Query().Get("takes"))
		if err != nil {
			http.Error(rw, err.Error(), http.StatusBadRequest)
			return
		}
		dt.mu.Lock()
		dt.delay, dt.dies = wait, r.URL.Query().Get("dies") == "1"
		dt.mu.Unlock()
		log.Printf("a create now takes %s, its container dies: %s", wait, r.URL.Query().Get("dies"))
	})
	log.Print("control on :9000")
	log.Fatal(http.ListenAndServe(":9000", ctl))
}
