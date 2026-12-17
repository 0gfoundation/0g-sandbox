package proxy

import (
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/0gfoundation/0g-sandbox/internal/auth"
	"github.com/0gfoundation/0g-sandbox/internal/grants"
	"github.com/ethereum/go-ethereum/common"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

func signedRequestOf(c *gin.Context) (auth.SignedRequest, string, bool) {
	wallet := c.GetString("wallet_address")
	raw, ok := c.Get("signed_request")
	if !ok {
		return auth.SignedRequest{}, wallet, false
	}
	req, ok := raw.(auth.SignedRequest)
	if !ok {
		return auth.SignedRequest{}, wallet, false
	}
	return req, wallet, true
}

// maxGrantBodyBytes caps a grant create body; a grant is a few dozen bytes.
const maxGrantBodyBytes = 4 << 10

// grantSigned returns the verified signed request of a grant endpoint. The
// grant endpoints accept only request-bound messages, whatever
// AUTH_REQUIRE_REQUEST_BINDING says: they are new, so no legacy client needs
// them, and the auth middleware has then checked that the signed action is
// this request's METHOD:path and that body_sha256 is the hash of the body
// that arrived, so the grant read from the body is the one the owner signed.
// The message must also name the provider (the middleware has checked it is
// this one), regardless of AUTH_STRICT.
func grantSigned(c *gin.Context, wantResource string, bindResource bool) (auth.SignedRequest, string, bool) {
	req, wallet, ok := signedRequestOf(c)
	if !ok {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing signed request"})
		return req, wallet, false
	}
	if req.BodySHA256 == "" {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "grant endpoints require a request-bound signature (action METHOD:path and body_sha256)"})
		return req, wallet, false
	}
	if req.Provider == "" {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "signed message must include the provider address"})
		return req, wallet, false
	}
	if bindResource && req.ResourceID != wantResource {
		c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "signed message bound to a different resource"})
		return req, wallet, false
	}
	return req, wallet, true
}

func (h *Handler) handleGrantCreate(c *gin.Context) {
	req, wallet, ok := grantSigned(c, "", false)
	if !ok {
		return
	}
	grantee := req.ResourceID
	if !common.IsHexAddress(grantee) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "grantee must be an address"})
		return
	}
	granteeAddr := common.HexToAddress(grantee)
	if granteeAddr == (common.Address{}) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "grantee must not be the zero address"})
		return
	}
	if strings.EqualFold(grantee, wallet) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "grantee must not be the signer"})
		return
	}
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxGrantBodyBytes+1))
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "read request body"})
		return
	}
	if len(body) > maxGrantBodyBytes {
		c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "grant body too large"})
		return
	}
	actions, validUntil, err := grants.ParsePayload(body, h.Grants.CurrentTime().Unix())
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	g := grants.Grant{
		Owner:      strings.ToLower(wallet),
		Grantee:    strings.ToLower(grantee),
		Actions:    actions,
		ValidUntil: validUntil,
		CreatedAt:  h.Grants.CurrentTime().Unix(),
	}
	if err := h.Grants.Put(c.Request.Context(), g); err != nil {
		h.log.Error("grant put", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "grant store failed"})
		return
	}
	c.JSON(http.StatusOK, g)
}

func (h *Handler) handleGrantRevoke(c *gin.Context) {
	grantee := c.Param("grantee")
	_, _, ok := grantSigned(c, grantee, true)
	if !ok {
		return
	}
	if !common.IsHexAddress(grantee) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "grantee must be an address"})
		return
	}
	revoked, err := h.Grants.Delete(c.Request.Context(), c.GetString("wallet_address"), grantee)
	if err != nil {
		h.log.Error("grant delete", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "grant store failed"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"revoked": revoked})
}

func (h *Handler) handleGrantList(c *gin.Context) {
	if _, _, ok := grantSigned(c, "", true); !ok {
		return
	}
	list, err := h.Grants.List(c.Request.Context(), c.GetString("wallet_address"))
	if err != nil {
		h.log.Error("grant list", zap.Error(err))
		c.JSON(http.StatusInternalServerError, gin.H{"error": "grant store failed"})
		return
	}
	if list == nil {
		list = []grants.Grant{}
	}
	c.JSON(http.StatusOK, gin.H{"grants": list})
}

func (h *Handler) handleGrantLookup(c *gin.Context) {
	owner := c.Param("owner")
	grantee := c.Param("grantee")
	if !common.IsHexAddress(owner) || !common.IsHexAddress(grantee) {
		c.JSON(http.StatusNotFound, gin.H{"error": "no grant"})
		return
	}
	g, err := h.Grants.Get(c.Request.Context(), owner, grantee)
	if err != nil || g == nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "no grant"})
		return
	}
	c.JSON(http.StatusOK, g)
}

func (h *Handler) withGrant(action string, next gin.HandlerFunc) gin.HandlerFunc {
	return func(c *gin.Context) {
		wallet := c.GetString("wallet_address")
		sb, err := h.dtona.GetSandbox(c.Request.Context(), c.Param("id"))
		if err != nil {
			next(c)
			return
		}
		owner := sb.Labels[ownerLabel]
		if owner == "" || strings.EqualFold(owner, wallet) {
			next(c)
			return
		}
		if h.Grants == nil {
			next(c)
			return
		}
		allowed, err := h.Grants.Allows(c.Request.Context(), owner, wallet, action)
		if err != nil {
			h.log.Error("grant check", zap.Error(err))
			c.AbortWithStatusJSON(http.StatusInternalServerError, gin.H{"error": "grant check failed"})
			return
		}
		if !allowed {
			next(c)
			return
		}
		h.log.Info(fmt.Sprintf("sandbox %s by grantee %s for owner %s", action, wallet, owner))
		c.Set("wallet_address", owner)
		c.Set("grantee", wallet)
		next(c)
	}
}
