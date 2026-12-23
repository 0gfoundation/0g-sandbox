package acctbroker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"go.uber.org/zap"
)

var (
	enterAccountPlaceLimit = 8
	enterTotalPlaceLimit   = 64
	enterStreamSpan        = 10 * time.Minute
	enterStallLimit        = 30 * time.Second
	enterAnswerLimit       = int64(256 << 20)
	toolboxBodyLimit       = int64(8 << 20)

	sshTokenMaxLen = 256
)

func (b *Broker) takePlace(accountID string) bool {
	b.enterMu.Lock()
	defer b.enterMu.Unlock()
	if b.enterPlaces == nil {
		b.enterPlaces = map[string]int{}
	}
	if b.enterPlaces[accountID] >= enterAccountPlaceLimit {
		return false
	}
	if b.enterTotal >= enterTotalPlaceLimit {
		return false
	}
	b.enterPlaces[accountID]++
	b.enterTotal++
	return true
}

func (b *Broker) releasePlace(accountID string) {
	b.enterMu.Lock()
	defer b.enterMu.Unlock()
	if b.enterPlaces == nil {
		return
	}
	if b.enterPlaces[accountID] > 0 {
		b.enterPlaces[accountID]--
	}
	if b.enterPlaces[accountID] == 0 {
		delete(b.enterPlaces, accountID)
	}
	if b.enterTotal > 0 {
		b.enterTotal--
	}
}

func (b *Broker) writeBusy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	writeUserError(w, http.StatusTooManyRequests, "busy", nil)
}

func enterLog(orderID, providerAppID, route string, status int, nbytes int64, took time.Duration) {
	zap.L().Info("sandbox entry",
		zap.String("order", orderID),
		zap.String("provider", providerAppID),
		zap.String("route", route),
		zap.Int("status", status),
		zap.Int64("bytes", nbytes),
		zap.Int64("duration_ms", took.Milliseconds()))
}

type sshAccessAnswer struct {
	Token      string    `json:"token"`
	ExpiresAt  time.Time `json:"expiresAt"`
	SSHCommand string    `json:"sshCommand"`
}

func sshPartChars(s string, maxLen int) bool {
	if s == "" || len(s) > maxLen || s[0] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

func hostChars(s string) bool {
	if s == "" || s[0] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '-':
		default:
			return false
		}
	}
	return true
}

type sshParts struct {
	port  string
	token string
	host  string
}

func splitSSHCommand(cmd string) (sshParts, bool) {
	var p sshParts
	if cmd == "" || strings.Contains(cmd, "  ") {
		return p, false
	}
	for i := 0; i < len(cmd); i++ {
		if cmd[i] == '\t' || cmd[i] == '\r' || cmd[i] == '\n' {
			return p, false
		}
	}
	parts := splitSpaced(cmd)
	if len(parts) < 2 || len(parts) > 4 || parts[0] != "ssh" {
		return p, false
	}
	rest := parts[1:]
	if i := indexOfArg(rest, "-p"); i >= 0 {
		if i+1 >= len(rest) {
			return p, false
		}
		p.port = rest[i+1]
		if !portInRange(p.port) {
			return p, false
		}
		rest = append(append([]string{}, rest[:i]...), rest[i+2:]...)
	}
	if len(rest) != 1 {
		return p, false
	}
	cred := rest[0]
	at := -1
	for i := 0; i < len(cred); i++ {
		if cred[i] == '@' {
			if at >= 0 {
				return p, false
			}
			at = i
		}
	}
	if at <= 0 || at == len(cred)-1 {
		return p, false
	}
	p.token, p.host = cred[:at], cred[at+1:]
	if !sshPartChars(p.token, sshTokenMaxLen) || !hostChars(p.host) {
		return p, false
	}
	return p, true
}

func splitSpaced(cmd string) []string {
	out := []string{}
	start := -1
	for i := 0; i <= len(cmd); i++ {
		if i == len(cmd) || cmd[i] == ' ' {
			if start >= 0 {
				out = append(out, cmd[start:i])
				start = -1
			}
			continue
		}
		if start < 0 {
			start = i
		}
	}
	return out
}

func indexOfArg(args []string, want string) int {
	for i, a := range args {
		if a == want {
			return i
		}
	}
	return -1
}

func portInRange(p string) bool {
	if len(p) == 0 || len(p) > 5 {
		return false
	}
	n := 0
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return false
		}
		n = n*10 + int(p[i]-'0')
	}
	return n >= 1 && n <= 65535
}

func (p sshParts) command() string {
	out := "ssh"
	if p.port != "" {
		out += " -p " + p.port
	}
	return out + " " + p.token + "@" + p.host
}

func (b *Broker) serveSSHAccess(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Has("on_behalf_of") {
		badField("on_behalf_of").write(w)
		return
	}
	uc, msg, ok := b.authenticateMessage(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	order, err := b.findOrderForAccount(r.Context(), uc.key.AccountID, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeUserError(w, http.StatusNotFound, "not_found", nil)
			return
		}
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return
	}
	listing, err := b.Store.GetListing(r.Context(), order.ProviderAppID)
	if err != nil {
		writeUserError(w, http.StatusBadGateway, "provider_unreachable", nil)
		return
	}
	if !b.takePlace(uc.key.AccountID) {
		b.writeBusy(w)
		return
	}
	defer b.releasePlace(uc.key.AccountID)
	body, ok := b.holdUserBody(w, r, msg, userBodyLimit)
	if !ok {
		return
	}
	if body == nil {
		body = []byte{}
	}
	payload, _ := json.Marshal(map[string]any{
		"account_id":   uc.key.AccountID,
		"principal_id": uc.key.PrincipalID,
		"key_id":       uc.key.KeyID,
	})
	started := time.Now()
	status, respBody, err := b.ProviderGateway.Forward(r.Context(), listing, http.MethodPost,
		"/api/sandbox/"+url.PathEscape(id)+"/ssh-access", body, payload)
	enterLog(order.ID, order.ProviderAppID, "ssh-access", status, int64(len(respBody)), time.Since(started))
	if err != nil {
		writeUserError(w, http.StatusBadGateway, "provider_unreachable", nil)
		return
	}
	if status == http.StatusUnauthorized {
		writeUserError(w, http.StatusBadGateway, "provider_unreachable", nil)
		return
	}
	if status >= 400 {
		if out, _, ok := parsedJSONBody(status, respBody); ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			w.Write(out)
			return
		}
		writeUserError(w, http.StatusBadGateway, "provider_unreachable", nil)
		return
	}
	var answer sshAccessAnswer
	err = json.Unmarshal(respBody, &answer)
	parts, ok := splitSSHCommand(answer.SSHCommand)
	if err != nil || !ok || answer.Token != parts.token || answer.ExpiresAt.IsZero() {
		writeUserError(w, http.StatusBadGateway, "provider_answer_invalid", nil)
		return
	}
	// A provider that does not know its own address writes localhost.
	if parts.host == "localhost" {
		at, err := url.Parse(listing.URL)
		if err != nil || !hostChars(at.Hostname()) && net.ParseIP(at.Hostname()) == nil {
			writeUserError(w, http.StatusBadGateway, "provider_answer_invalid", nil)
			return
		}
		parts.host = at.Hostname()
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	w.Write(writeJSON(0, map[string]any{
		"token":      answer.Token,
		"expiresAt":  answer.ExpiresAt,
		"sshCommand": parts.command(),
	}))
}

type providerStream interface {
	Stream(ctx context.Context, listing *Listing, method, pathAndQuery, contentType string, body, payload []byte, span time.Duration) (*http.Response, func(), error)
}

var toolboxPassedHeaders = []string{"Content-Type", "Content-Length", "Content-Disposition", "Cache-Control"}

// readsOneWay is the provider's own rule (internal/proxy/pathguard.go): no path
// that means another place once somebody cleans it or decodes it again.
func readsOneWay(u *url.URL) bool {
	clean := path.Clean(u.Path)
	if strings.HasSuffix(u.Path, "/") {
		clean += "/"
	}
	written := strings.ToLower(u.EscapedPath())
	for _, hidden := range []string{"%2e", "%2f", "%5c", "%25"} {
		if strings.Contains(written, hidden) {
			return false
		}
	}
	return clean == u.Path
}

func toolboxForwardPath(u *url.URL, id string) (string, bool) {
	written := u.EscapedPath()
	seg, rest, _ := strings.Cut(strings.TrimPrefix(written, "/api/toolbox/"), "/")
	decoded, err := url.PathUnescape(seg)
	return written, err == nil && decoded == id && rest != "" && readsOneWay(u)
}

// userSide is the user's end of a transfer, which may take long as long as it
// moves: a user who leaves something lying for enterStallLimit gives the place
// back. While the provider has nothing to say, the user owes nothing.
type userSide struct {
	w     http.ResponseWriter
	conn  *http.ResponseController
	until time.Time
}

func newUserSide(w http.ResponseWriter) *userSide {
	u := &userSide{w: w, conn: http.NewResponseController(w), until: time.Now().Add(enterStreamSpan)}
	// The server's own WriteTimeout counts from the request's head, upload included.
	u.owesNothing()
	return u
}

func (u *userSide) owesNothing() { _ = u.conn.SetWriteDeadline(u.until.Add(enterStallLimit)) }

func (u *userSide) mustTake() { _ = u.conn.SetWriteDeadline(u.deadline()) }

func (u *userSide) deadline() time.Time {
	if next := time.Now().Add(enterStallLimit); next.Before(u.until) {
		return next
	}
	return u.until
}

func (u *userSide) send(piece []byte) error {
	u.mustTake()
	defer u.owesNothing()
	if _, err := u.w.Write(piece); err != nil {
		return err
	}
	if err := u.conn.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	return nil
}

type userUpload struct {
	io.ReadCloser
	from *userSide
}

func (u userUpload) Read(b []byte) (int, error) {
	_ = u.from.conn.SetReadDeadline(u.from.deadline())
	return u.ReadCloser.Read(b)
}

// writeStreamed hands on each piece as it comes: somebody follows a log.
func writeStreamed(to *userSide, src io.Reader, limit int64) (int64, bool) {
	buf := make([]byte, 32<<10)
	total := int64(0)
	for total < limit {
		n, err := src.Read(buf[:min(int64(len(buf)), limit-total)])
		if n > 0 {
			if to.send(buf[:n]) != nil {
				return total, false
			}
			total += int64(n)
		}
		if err == io.EOF {
			return total, false
		}
		if err != nil {
			return total, true
		}
	}
	for {
		n, err := src.Read(buf)
		if n > 0 {
			return total, true
		}
		if err != nil {
			if err == io.EOF {
				return total, false
			}
			return total, true
		}
	}
}

func (b *Broker) serveToolbox(w http.ResponseWriter, r *http.Request) {
	// Over HTTP/1.0 an answer that breaks off would end like a whole one.
	if !r.ProtoAtLeast(1, 1) {
		writeUserError(w, http.StatusHTTPVersionNotSupported, "http_1_1_needed", nil)
		return
	}
	streamer, ok := b.ProviderGateway.(providerStream)
	if !ok {
		writeUserError(w, http.StatusBadGateway, "provider_unreachable", nil)
		return
	}
	uc, msg, ok := b.authenticateMessage(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	order, err := b.findOrderForAccount(r.Context(), uc.key.AccountID, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			writeUserError(w, http.StatusNotFound, "not_found", nil)
			return
		}
		writeUserError(w, http.StatusInternalServerError, "internal_error", nil)
		return
	}
	listing, err := b.Store.GetListing(r.Context(), order.ProviderAppID)
	if err != nil {
		writeUserError(w, http.StatusBadGateway, "provider_unreachable", nil)
		return
	}
	forward, ok := toolboxForwardPath(r.URL, id)
	if !ok {
		writeUserError(w, http.StatusBadRequest, "bad_request", nil)
		return
	}
	if r.Header.Get("Upgrade") != "" {
		writeUserError(w, http.StatusForbidden, "not_offered", nil)
		return
	}
	if !b.takePlace(uc.key.AccountID) {
		b.writeBusy(w)
		return
	}
	defer b.releasePlace(uc.key.AccountID)
	// Without a body the server already listens for the user's leaving, and a
	// deadline would look like it.
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = userUpload{r.Body, newUserSide(w)}
	}
	body, ok := b.holdUserBody(w, r, msg, toolboxBodyLimit)
	if !ok {
		return
	}
	if body == nil {
		body = []byte{}
	}
	if r.URL.RawQuery != "" {
		forward += "?" + r.URL.RawQuery
	}
	payload, _ := json.Marshal(map[string]any{
		"account_id":   uc.key.AccountID,
		"principal_id": uc.key.PrincipalID,
		"key_id":       uc.key.KeyID,
	})
	user := newUserSide(w)
	started := time.Now()
	resp, cancel, err := streamer.Stream(r.Context(), listing, r.Method, forward, r.Header.Get("Content-Type"), body, payload, enterStreamSpan)
	if err != nil {
		enterLog(order.ID, order.ProviderAppID, "toolbox", 0, 0, time.Since(started))
		writeUserError(w, http.StatusBadGateway, "provider_unreachable", nil)
		return
	}
	defer cancel()
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		enterLog(order.ID, order.ProviderAppID, "toolbox", resp.StatusCode, 0, time.Since(started))
		writeUserError(w, http.StatusBadGateway, "provider_unreachable", nil)
		return
	}
	for _, name := range toolboxPassedHeaders {
		if v := resp.Header.Get(name); v != "" {
			w.Header().Set(name, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	n, cut := int64(0), false
	if user.send(nil) == nil {
		n, cut = writeStreamed(user, resp.Body, enterAnswerLimit)
	}
	user.mustTake() // the end of the answer, which the server writes
	enterLog(order.ID, order.ProviderAppID, "toolbox", resp.StatusCode, n, time.Since(started))
	if cut {
		panic(http.ErrAbortHandler)
	}
}
