package appcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/appauth"
)

const (
	scanAnswerLimit = 8 << 20
	scanCallLimit   = 10 * time.Second
	scanEventLimit  = 1000
	scanMaxAge      = 15 * time.Minute
)

// startOperations are the measured operations that put code into containers.
var startOperations = []string{"start_app", "start_service"}

// Scan reads measured starts from the scan that the local tapp trusts.
type Scan struct {
	mu      sync.Mutex
	pin     string
	client  *http.Client
	Client  func(pin string) (*http.Client, error) // nil: a client that accepts only the pinned key
	MaxAge  time.Duration
	PerCall time.Duration
}

func pinnedClient(pin string) (*http.Client, error) {
	cfg, err := appauth.PinnedTLSConfig([]string{pin})
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Transport:     &http.Transport{TLSClientConfig: cfg, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: scanCallLimit},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}, nil
}

func (s *Scan) clientFor(pin string) (*http.Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil && s.pin == pin {
		return s.client, nil
	}
	build := s.Client
	if build == nil {
		build = pinnedClient
	}
	c, err := build(pin)
	if err != nil {
		return nil, err
	}
	s.client, s.pin = c, pin
	return c, nil
}

// ErrTooMuch is the one error of Running that is a fact about the application.
var ErrTooMuch = errors.New("it has started more different code than can be judged")

// readingLimit is the number of images and files in all starts together. A start
// of the sandbox provider names about 25, and a restart of the same code adds none.
var readingLimit = 5000

func (r Running) size() int {
	n := 0
	for _, node := range r.Nodes {
		n += len(node.Others)
		for _, s := range node.Starts {
			n += 1 + len(s.Images) + len(s.Files)
		}
	}
	return n
}

// Running reads what every node has started since it booted. An error says that
// the scan could not be read, never that the code is wrong.
func (s *Scan) Running(ctx context.Context, scanURL, scanPin, appID string, nodes []string) (Running, error) {
	base, err := scanBase(scanURL)
	if err != nil {
		return Running{}, err
	}
	pin := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(scanPin), "0x"))
	if pin == "" {
		return Running{}, errors.New("scan: no pinned key")
	}
	client, err := s.clientFor(pin)
	if err != nil {
		return Running{}, fmt.Errorf("scan: %w", err)
	}
	if len(nodes) == 0 {
		return Running{}, errors.New("scan: no node to ask about")
	}
	out := Running{}
	for _, signer := range nodes {
		node := Node{Signer: strings.ToLower(signer), Starts: []Start{}, Others: []string{}}
		for _, op := range startOperations {
			if err := s.readStarts(ctx, client, base, appID, op, &node); err != nil {
				return Running{}, fmt.Errorf("scan: %s of %s on %s: %w", op, appID, signer, err)
			}
		}
		slices.Sort(node.Others)
		node.Others = slices.Compact(node.Others)
		out.Nodes = append(out.Nodes, node)
		if out.size() > readingLimit {
			return Running{}, ErrTooMuch
		}
	}
	return out, nil
}

// CurrentNodes asks the scan which machines are registered for the application.
// The broker takes them from its tapp instead, which has verified each one.
func (s *Scan) CurrentNodes(ctx context.Context, scanURL, scanPin, appID string) ([]string, error) {
	base, err := scanBase(scanURL)
	if err != nil {
		return nil, err
	}
	client, err := s.clientFor(strings.ToLower(strings.TrimPrefix(scanPin, "0x")))
	if err != nil {
		return nil, err
	}
	raw, err := s.get(ctx, client, scanEndpoint(base, "apps", url.PathEscape(appID)))
	if err != nil {
		return nil, err
	}
	var a struct {
		Signers []string `json:"current_signers"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}
	return a.Signers, nil
}

func scanEndpoint(base *url.URL, parts ...string) *url.URL {
	if strings.HasSuffix(strings.TrimRight(base.Path, "/"), "/api") {
		return base.JoinPath(parts...)
	}
	return base.JoinPath("api").JoinPath(parts...)
}

func (s *Scan) get(ctx context.Context, client *http.Client, u *url.URL) ([]byte, error) {
	perCall := s.PerCall
	if perCall <= 0 {
		perCall = scanCallLimit
	}
	ctx, cancel := context.WithTimeout(ctx, perCall)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, scanAnswerLimit+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > scanAnswerLimit {
		return nil, errors.New("the answer is too long")
	}
	return raw, nil
}

func scanBase(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("scan: the address must be https, without user, query or fragment")
	}
	return u, nil
}

type scanAnswer struct {
	AppID string `json:"app_id"`
	Now   int64  `json:"now"`
	Nodes []struct {
		Signer    string      `json:"signer"`
		CheckedAt int64       `json:"checked_at"`
		Error     *string     `json:"error"`
		InScope   int         `json:"in_scope"`
		Returned  int         `json:"returned"`
		Events    []scanEvent `json:"events"`
	} `json:"nodes"`
}

type scanEvent struct {
	Operation     string          `json:"operation"`
	DigestMatches bool            `json:"digest_matches"`
	Payload       json.RawMessage `json:"payload"`
}

func (s *Scan) readStarts(ctx context.Context, client *http.Client, base *url.URL, appID, op string, node *Node) error {
	u := scanEndpoint(base, "apps", url.PathEscape(appID), "events")
	u.RawQuery = url.Values{"signer": {node.Signer}, "operation": {op}, "scope": {"all"}, "limit": {strconv.Itoa(scanEventLimit)}}.Encode()
	raw, err := s.get(ctx, client, u)
	if err != nil {
		return err
	}
	var a scanAnswer
	if err := json.Unmarshal(raw, &a); err != nil {
		return err
	}
	if a.AppID != appID || len(a.Nodes) != 1 || !strings.EqualFold(a.Nodes[0].Signer, node.Signer) {
		return errors.New("the answer is about something else")
	}
	n := a.Nodes[0]
	if n.Error != nil {
		return fmt.Errorf("the node is not verified: %.200s", *n.Error)
	}
	maxAge := s.MaxAge
	if maxAge <= 0 {
		maxAge = scanMaxAge
	}
	if age := a.Now - n.CheckedAt; n.CheckedAt <= 0 || age < 0 || age > int64(maxAge/time.Second) {
		return fmt.Errorf("the observation is %d s old", age)
	}
	if n.Returned != n.InScope || len(n.Events) != n.InScope {
		return fmt.Errorf("%d of %d events", len(n.Events), n.InScope)
	}
	for _, ev := range n.Events {
		if ev.Operation != op {
			return fmt.Errorf("an event of %q", ev.Operation)
		}
		var named struct {
			AppID string `json:"app_id"`
		}
		if json.Unmarshal(ev.Payload, &named) != nil || named.AppID == "" || !ev.DigestMatches {
			node.add(Start{}) // it may be this application's
			continue
		}
		if named.AppID != appID {
			node.Others = append(node.Others, named.AppID)
			continue
		}
		node.add(readStart(ev.Payload))
	}
	return nil
}

func readStart(payload []byte) Start {
	var p struct {
		Result      string            `json:"result"`
		Timestamp   int64             `json:"timestamp"`
		ComposeHash string            `json:"compose_hash"`
		Images      map[string]string `json:"image_hash"`
		Files       map[string]string `json:"volumes_hash"`
	}
	if json.Unmarshal(payload, &p) != nil || p.Timestamp <= 0 {
		return Start{}
	}
	return Start{At: p.Timestamp, Result: p.Result, Proven: true, ComposeHash: p.ComposeHash, Images: p.Images, Files: p.Files}
}
