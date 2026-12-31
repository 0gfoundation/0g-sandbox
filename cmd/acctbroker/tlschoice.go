package main

import (
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"os"
	"sync"
	"time"

	"go.uber.org/zap"
)

// tlsChoice serves the chain of TLS_CERT_FILE, which a browser trusts, while it
// is valid, and the app's own certificate at all other times. Both hold the
// attested TLS key, and that key is what the callers pin.
type tlsChoice struct {
	app, chain *tls.Certificate
	now        func() time.Time
	log        *zap.Logger
	mu         sync.Mutex
	served     bool
}

func newTLSChoice(path string, app tls.Certificate, log *zap.Logger, now func() time.Time) *tlsChoice {
	c := &tlsChoice{app: &app, now: now, log: log}
	if path == "" {
		return c
	}
	chain, why := readTLSChain(path, app.PrivateKey)
	if why == "" {
		c.chain = chain
		why = c.notNow()
	}
	if why != "" {
		log.Warn("the chain of TLS_CERT_FILE is not served", zap.String("reason", why), zap.String("file", path))
		return c
	}
	log.Info("serving the chain of TLS_CERT_FILE", zap.String("file", path), zap.Time("expires", chain.Leaf.NotAfter))
	return c
}

func (c *tlsChoice) certificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	if c.chain == nil {
		return c.app, nil
	}
	why := c.notNow()
	c.mu.Lock()
	ended := c.served && why != ""
	c.served = why == ""
	c.mu.Unlock()
	if ended {
		c.log.Warn("the chain of TLS_CERT_FILE is no longer served", zap.String("reason", why))
	}
	if why != "" {
		return c.app, nil
	}
	return c.chain, nil
}

func (c *tlsChoice) notNow() string {
	switch now := c.now(); {
	case now.Before(c.chain.Leaf.NotBefore):
		return "it is not valid yet"
	case now.After(c.chain.Leaf.NotAfter):
		return "it is expired"
	}
	return ""
}

func readTLSChain(path string, key crypto.PrivateKey) (*tls.Certificate, string) {
	rest, err := os.ReadFile(path)
	if err != nil {
		return nil, "the file cannot be read: " + err.Error()
	}
	chain := &tls.Certificate{PrivateKey: key}
	for {
		var block *pem.Block
		if block, rest = pem.Decode(rest); block == nil {
			break
		}
		if block.Type == "CERTIFICATE" {
			chain.Certificate = append(chain.Certificate, block.Bytes)
		}
	}
	if len(chain.Certificate) == 0 {
		return nil, "the file is not a PEM chain"
	}
	for i, der := range chain.Certificate {
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, fmt.Sprintf("its certificate %d cannot be read: %v", i+1, err)
		}
		if i == 0 {
			chain.Leaf = cert
		}
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return nil, "the attested key cannot sign"
	}
	own, ok := signer.Public().(interface{ Equal(crypto.PublicKey) bool })
	if !ok || !own.Equal(chain.Leaf.PublicKey) {
		return nil, "it was not issued for the attested key"
	}
	return chain, ""
}
