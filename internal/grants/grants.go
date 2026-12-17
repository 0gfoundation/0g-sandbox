package grants

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

type Grant struct {
	Owner      string   `json:"owner"`
	Grantee    string   `json:"grantee"`
	Actions    []string `json:"actions"`
	ValidUntil int64    `json:"valid_until"`
	CreatedAt  int64    `json:"created_at"`
}

type Store struct {
	RDB *redis.Client
	Now func() time.Time
}

func key(owner, grantee string) string {
	return "grant:" + strings.ToLower(owner) + ":" + strings.ToLower(grantee)
}

func setKey(owner string) string {
	return "grants:" + strings.ToLower(owner)
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Store) CurrentTime() time.Time { return s.now() }

func (s *Store) Put(ctx context.Context, g Grant) error {
	raw, err := json.Marshal(g)
	if err != nil {
		return err
	}
	k := key(g.Owner, g.Grantee)
	if g.ValidUntil > 0 {
		ttl := time.Duration(g.ValidUntil-s.now().Unix()) * time.Second
		if ttl <= 0 {
			ttl = time.Millisecond
		}
		if err := s.RDB.Set(ctx, k, raw, ttl).Err(); err != nil {
			return err
		}
	} else if err := s.RDB.Set(ctx, k, raw, 0).Err(); err != nil {
		return err
	}
	return s.RDB.SAdd(ctx, setKey(g.Owner), strings.ToLower(g.Grantee)).Err()
}

func (s *Store) Get(ctx context.Context, owner, grantee string) (*Grant, error) {
	raw, err := s.RDB.Get(ctx, key(owner, grantee)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var g Grant
	if err := json.Unmarshal(raw, &g); err != nil {
		return nil, err
	}
	if g.ValidUntil > 0 && g.ValidUntil <= s.now().Unix() {
		return nil, nil
	}
	return &g, nil
}

func (s *Store) Delete(ctx context.Context, owner, grantee string) (bool, error) {
	n, err := s.RDB.Del(ctx, key(owner, grantee)).Result()
	if err != nil {
		return false, err
	}
	if _, err := s.RDB.SRem(ctx, setKey(owner), strings.ToLower(grantee)).Result(); err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *Store) List(ctx context.Context, owner string) ([]Grant, error) {
	members, err := s.RDB.SMembers(ctx, setKey(owner)).Result()
	if err != nil {
		return nil, err
	}
	var out []Grant
	for _, grantee := range members {
		g, err := s.Get(ctx, owner, grantee)
		if err != nil {
			return nil, err
		}
		if g == nil {
			if _, err := s.RDB.SRem(ctx, setKey(owner), grantee).Result(); err != nil {
				return nil, err
			}
			continue
		}
		out = append(out, *g)
	}
	return out, nil
}

func (s *Store) Allows(ctx context.Context, owner, grantee, action string) (bool, error) {
	g, err := s.Get(ctx, owner, grantee)
	if err != nil || g == nil {
		return false, err
	}
	for _, a := range g.Actions {
		if a == action {
			return true, nil
		}
	}
	return false, nil
}

func ParsePayload(raw []byte, now int64) ([]string, int64, error) {
	var p struct {
		Actions    []string `json:"actions"`
		ValidUntil int64    `json:"valid_until"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return nil, 0, err
	}
	if err := ensureTrailingJSON(dec); err != nil {
		return nil, 0, err
	}
	if len(p.Actions) == 0 {
		return nil, 0, fmt.Errorf("actions must not be empty")
	}
	seen := make(map[string]bool, len(p.Actions))
	for _, a := range p.Actions {
		if a != "start" && a != "stop" {
			return nil, 0, fmt.Errorf("unknown action %q", a)
		}
		if seen[a] {
			return nil, 0, fmt.Errorf("duplicate action %q", a)
		}
		seen[a] = true
	}
	if p.ValidUntil != 0 && p.ValidUntil <= now {
		return nil, 0, fmt.Errorf("valid_until must be in the future")
	}
	return p.Actions, p.ValidUntil, nil
}

// ensureTrailingJSON refuses anything after the payload object but
// whitespace: a second JSON value and invalid bytes alike.
func ensureTrailingJSON(dec *json.Decoder) error {
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("unexpected data after the payload object")
	}
	return nil
}
