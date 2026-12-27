package accounthttp

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/0gfoundation/0g-sandbox/internal/acctbroker"
)

const (
	DefaultMaxAnswerBytes = 16 << 20
	connectLimit          = 10 * time.Second
)

// One HTTP/2 connection carries every call. When it dies without a word (a gateway that forgot it), each call on it would
// wait to its end, until the system gives the connection up a quarter of an hour later: a silent connection is asked for a
// sign of life and given up without one.
var (
	pingAfter = 10 * time.Second
	pingLimit = 5 * time.Second
)

var (
	ErrMalformedAnswer = errors.New("accounthttp: the account service's answer is malformed")
	errNoAnswer        = errors.New("accounthttp: no answer from the account service")
	errCallEnded       = errors.New("accounthttp: the call was not answered before its context ended")
)

type Config struct {
	URL       string
	AllowHTTP bool
	Key       *ecdsa.PrivateKey
	AppID     string
	Now       func() time.Time
}

type Client struct {
	scheme    string
	host      string
	key       *ecdsa.PrivateKey
	appID     string
	now       func() time.Time
	http      *http.Client
	maxAnswer int64

	OnRegistered func(product string, scopes []string)
	OnWaiting    func(err error, again time.Duration)
	rereg        chan struct{}
	generation   atomic.Uint64
}

func CheckURL(raw string, allowHTTP bool) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil, u.Scheme != "http" && u.Scheme != "https", u.Host == "", u.User != nil,
		u.Path != "" && u.Path != "/", u.RawQuery != "", u.Fragment != "":
		return errors.New("accounthttp: the account service's URL must be http(s)://host[:port], " +
			"with no path, query, fragment or user")
	case u.Scheme == "http" && !allowHTTP:
		return errors.New("accounthttp: the account service's URL must be https, or http only while " +
			"MOCK_TEE is set")
	}
	return nil
}

func New(cfg Config) (*Client, error) {
	if err := CheckURL(cfg.URL, cfg.AllowHTTP); err != nil {
		return nil, err
	}
	if cfg.Key == nil {
		return nil, errors.New("accounthttp: no app signer key")
	}
	u, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{
		Proxy:               nil,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: connectLimit,
		DialContext:         (&net.Dialer{Timeout: connectLimit, KeepAlive: 15 * time.Second}).DialContext,
		HTTP2:               &http.HTTP2Config{SendPingTimeout: pingAfter, PingTimeout: pingLimit, WriteByteTimeout: pingAfter},
	}
	c := &Client{
		scheme:    u.Scheme,
		host:      u.Host,
		key:       cfg.Key,
		appID:     cfg.AppID,
		now:       cfg.Now,
		http:      &http.Client{Transport: tr, CheckRedirect: noRedirect},
		maxAnswer: DefaultMaxAnswerBytes,
		rereg:     make(chan struct{}, 1),
	}
	if c.now == nil {
		c.now = time.Now
	}
	return c, nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

var _ acctbroker.AccountClient = (*Client)(nil)

type statusError struct {
	Status        int
	Code, Message string
	body          []byte
}

func (e *statusError) Error() string {
	s := "accounthttp: the account service answered " + itoa(e.Status)
	if e.Code != "" {
		s += " " + e.Code
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// Is: what was sent is refused, however often it is sent. Any other status is about the caller, the service or something in between.
func (e *statusError) Is(target error) bool {
	if target != acctbroker.ErrRefused {
		return false
	}
	switch e.Status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

func itoa(n int) string { return fmt.Sprintf("%d", n) }

const (
	maxErrorBytes = 64 << 10
)

func readError(resp *http.Response) *statusError {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
	e := &statusError{Status: resp.StatusCode, body: body}
	var answer struct {
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &answer) == nil && answer.Error != nil && answer.Error.Code != "" {
		e.Code, e.Message = answer.Error.Code, answer.Error.Message
	}
	return e
}

func (c *Client) call(ctx context.Context, method, path string, query url.Values, in, out any) error {
	var body []byte
	var rd io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("accounthttp: encoding the body of %s %s: %w", method, path, err)
		}
		body, rd = b, bytes.NewReader(b)
	}
	u := url.URL{Scheme: c.scheme, Host: c.host, Path: path, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return fmt.Errorf("accounthttp: building %s %s: %w", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if err := signRequest(req, c.key, body, c.now()); err != nil {
		return err
	}
	gen := c.generation.Load()
	resp, err := c.http.Do(req)
	if err != nil {
		return lost(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		e := readError(resp)
		if e.Status == http.StatusUnauthorized && e.Code == "invalid_credential" && gen == c.generation.Load() {
			c.requestReregistration()
		}
		return e
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, min(c.maxAnswer, math.MaxInt64-1)+1))
	if err != nil {
		return lost(ctx, err)
	}
	if int64(len(data)) > c.maxAnswer {
		return fmt.Errorf("%w: %s %s answered over %d bytes", ErrMalformedAnswer, method, path, c.maxAnswer)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%w: %s %s answered another shape", ErrMalformedAnswer, method, path)
	}
	return nil
}

// lost says why a call got no answer, or only a part of one, and names no address.
func lost(ctx context.Context, err error) error {
	var name *net.DNSError
	var certificate *tls.CertificateVerificationError
	switch {
	case ctx.Err() != nil:
		return errCallEnded
	case errors.As(err, &name):
		return fmt.Errorf("%w: its name is not known", errNoAnswer)
	case errors.As(err, &certificate):
		return fmt.Errorf("%w: its certificate is not trusted", errNoAnswer)
	case errors.Is(err, syscall.ECONNREFUSED):
		return fmt.Errorf("%w: the connection was refused", errNoAnswer)
	}
	return errNoAnswer
}

func (c *Client) requestReregistration() {
	select {
	case c.rereg <- struct{}{}:
	default:
	}
}

func (c *Client) wantReregistration() bool {
	select {
	case <-c.rereg:
		return true
	default:
		return false
	}
}
