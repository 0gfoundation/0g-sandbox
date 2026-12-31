// Package code names the releases of the production-mode run: what the fake scan
// reports as started and what the broker's list approves come from here.
package code

import (
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"

	"github.com/0gfoundation/0g-sandbox/internal/appcode"
)

func image(s string) string {
	h := sha256.Sum256([]byte(s))
	return "sha256:" + hex.EncodeToString(h[:])
}

func file(s string) string {
	h := sha512.Sum384([]byte(s))
	return hex.EncodeToString(h[:])
}

func Release(name string) appcode.Release {
	return appcode.Release{
		Name: name, ComposeHash: file("compose " + name),
		Images:    map[string]string{"sandbox": image("sandbox " + name), "runner": image("runner " + name)},
		Files:     map[string]string{"config.yaml": file("config.yaml")},
		FreeFiles: []string{".env"},
	}
}

// Measured are the files of a start: the fixed ones and the operator's own.
func Measured(name string) map[string]string {
	return map[string]string{"config.yaml": file("config.yaml"), ".env": file(".env of the operator " + name)}
}
