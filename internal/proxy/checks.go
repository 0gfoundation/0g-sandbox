package proxy

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/0gfoundation/0g-sandbox/internal/billing"
	"github.com/0gfoundation/0g-sandbox/internal/daytona"
	"github.com/0gfoundation/0g-sandbox/internal/registry"
)

const (
	issuerTimeout     = 5 * time.Second
	issuerStaysFresh  = 3 * time.Second
	issuerTries       = 4
	releaseWithinSecs = 2
)

var (
	issuerPause = 400 * time.Millisecond
	errGivenUp  = errors.New("the check was given up")
)

type soon[T any] struct {
	done chan struct{}
	got  T
	err  error
}

func begin[T any](log *zap.Logger, run func() (T, error)) *soon[T] {
	s := &soon[T]{done: make(chan struct{}), err: errGivenUp}
	go func() {
		defer close(s.done)
		defer func() {
			if r := recover(); r != nil {
				log.Error("a check of a request broke", zap.Any("panic", r), zap.Stack("stack"))
				s.err = fmt.Errorf("the check broke: %v", r)
			}
		}()
		s.got, s.err = run()
	}()
	return s
}

func (s *soon[T]) wait() (T, error) {
	<-s.done
	return s.got, s.err
}

type refusal struct {
	status int
	body   gin.H
}

func (r *refusal) Error() string { return fmt.Sprint(r.body["error"]) }

func refused(status int, format string, args ...any) *refusal {
	return &refusal{status: status, body: gin.H{"error": fmt.Sprintf(format, args...)}}
}

func (r *refusal) with(detail error) *refusal {
	r.body["detail"] = detail.Error()
	return r
}

func answer(c *gin.Context, err error) {
	var r *refusal
	switch {
	case c.Request.Context().Err() != nil:
		r = refused(http.StatusServiceUnavailable, "the request ended before its checks did")
	case !errors.As(err, &r):
		r = refused(http.StatusInternalServerError, "a check of the request could not be finished")
	}
	c.JSON(r.status, r.body)
}

func (h *Handler) acknowledges(ctx context.Context, wallet string) *soon[bool] {
	return begin(h.log, func() (bool, error) {
		if h.ackCheck == nil {
			return true, nil
		}
		return h.ackCheck.IsAcknowledged(ctx, common.HexToAddress(wallet))
	})
}

func (h *Handler) refuseWithoutAck(wallet string, asked *soon[bool]) error {
	acked, err := asked.wait()
	switch {
	case err != nil:
		h.log.Error("ack check", zap.String("wallet", wallet), zap.Error(err))
		return refused(http.StatusBadGateway, "acknowledgement check failed")
	case !acked:
		return refused(http.StatusPaymentRequired, "TEE signer not acknowledged")
	}
	return nil
}

type claim struct {
	h             *Handler
	wallet        string
	required      *big.Int
	held, pending *big.Int
	total         *big.Int
	reserved      bool
	balance       *soon[*big.Int]
}

func (h *Handler) claimBalance(ctx context.Context, wallet string, required *big.Int) *claim {
	c := &claim{h: h, wallet: wallet, required: required}
	ttl := time.Duration(h.voucherIntervalSec*2) * time.Second
	total, err := billing.Reserve(ctx, h.rdb, wallet, h.providerAddress, required, ttl)
	if err != nil {
		h.log.Warn("balance reservation failed; advisory check only", zap.String("wallet", wallet), zap.Error(err))
		total = new(big.Int).Add(billing.GetReserved(ctx, h.rdb, wallet, h.providerAddress), required)
	}
	c.total, c.reserved = total, err == nil
	c.held, c.pending = h.outstandingDebt(ctx, wallet)
	c.balance = begin(h.log, func() (*big.Int, error) { return c.read(ctx) })
	return c
}

func (c *claim) read(ctx context.Context) (*big.Int, error) {
	return c.h.balCheck.GetBalance(ctx, common.HexToAddress(c.wallet), common.HexToAddress(c.h.providerAddress))
}

func (c *claim) release() {
	if c == nil || !c.reserved {
		return
	}
	c.reserved = false
	limit := releaseWithinSecs * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	billing.Release(ctx, c.h.rdb.WithTimeout(limit), c.wallet, c.h.providerAddress, c.required)
}

func (c *claim) left(balance *big.Int) *big.Int {
	left := new(big.Int).Sub(balance, c.held)
	left.Sub(left, c.pending)
	return left.Sub(left, c.total)
}

func (c *claim) refuseWithoutMoney(ctx context.Context, topUp func() error) (covered bool, err error) {
	failed := func(err error) error {
		c.h.log.Error("balance check", zap.String("wallet", c.wallet), zap.Error(err))
		return refused(http.StatusBadGateway, "balance check failed")
	}
	balance, err := c.balance.wait()
	if err != nil {
		return false, failed(err)
	}
	left := c.left(balance)
	if left.Sign() >= 0 {
		return true, nil
	}
	if topUp != nil && topUp() == nil {
		if balance, err = c.read(ctx); err != nil {
			return false, failed(err)
		}
		left = c.left(balance)
	}
	if left.Sign() >= 0 {
		return false, nil
	}
	available := left.Add(left, c.required)
	if available.Sign() < 0 {
		available = new(big.Int)
	}
	r := refused(http.StatusPaymentRequired, "insufficient balance")
	r.body["available"] = available.String()
	r.body["required"] = c.required.String()
	r.body["outstanding_debt"] = c.held.String()
	r.body["pending_settlement"] = c.pending.String()
	return false, r
}

type sealedImage struct {
	ref        string
	hash       string
	snapshotID string
}

func (h *Handler) sealedImageOf(ctx context.Context, body []byte, snap *daytona.Snapshot, snapName string) (sealedImage, error) {
	src, err := h.resolveImageRef(ctx, body)
	switch {
	case errors.Is(err, errSnapshotOverridesImage):
		return sealedImage{}, refused(http.StatusBadRequest, "%v", err)
	case err != nil:
		return sealedImage{}, refused(http.StatusBadRequest, "sealed containers require an image or snapshot: %v", err)
	case src.snapshotID != "" && snap != nil && snap.ID != src.snapshotID:
		return sealedImage{}, refused(http.StatusBadRequest, "snapshot %q matches more than one snapshot record", snapName)
	}
	hash, err := registry.GetDigest(ctx, src.image)
	if err != nil {
		return sealedImage{}, refused(http.StatusUnprocessableEntity, "sealed containers require the image to be present in the registry").with(err)
	}
	if src.snapshotID != "" {
		if status, err := checkSnapshotRunsImage(ctx, src, hash); status == http.StatusBadRequest {
			return sealedImage{}, refused(status, "%v", err)
		} else if err != nil {
			return sealedImage{}, refused(status, "sealed containers require the snapshot's images to be readable").with(err)
		}
	}
	return sealedImage{ref: src.image, hash: hash, snapshotID: src.snapshotID}, nil
}

type issuerRead struct {
	issuer SealIssuer
	at     time.Time
}

func (h *Handler) readIssuer(ctx context.Context) (issuerRead, error) {
	until, cancel := context.WithTimeout(ctx, issuerTimeout)
	defer cancel()
	for try := 1; ; try++ {
		issuer, err := h.SealIssuer(until)
		if err = errors.Join(err, until.Err()); err == nil {
			return issuerRead{issuer: issuer, at: time.Now()}, nil
		}
		if ctx.Err() != nil {
			return issuerRead{}, ctx.Err()
		}
		h.log.Warn("sealed issuer authentication failed", zap.Int("try", try), zap.Error(err))
		if try < issuerTries {
			select {
			case <-time.After(issuerPause):
				continue
			case <-until.Done():
			}
		}
		return issuerRead{}, refused(http.StatusServiceUnavailable, "sealed issuer authentication unavailable")
	}
}

func (h *Handler) currentIssuer(ctx context.Context, asked *soon[issuerRead]) (SealIssuer, error) {
	read, err := asked.wait()
	if err == nil && time.Since(read.at) > issuerStaysFresh {
		read, err = h.readIssuer(ctx)
	}
	return read.issuer, err
}
