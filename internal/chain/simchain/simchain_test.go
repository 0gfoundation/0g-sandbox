package simchain

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTheCodeIsMadeFromTheContractsAsTheyAre(t *testing.T) {
	list, err := os.ReadFile("sources.sha256")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(list)), "\n") {
		want, path, _ := strings.Cut(line, "  ")
		source, err := os.ReadFile(filepath.Join("../../../contracts/src", path))
		if err != nil {
			t.Fatal(err)
		}
		if sum := sha256.Sum256(source); hex.EncodeToString(sum[:]) != want {
			t.Errorf("contracts/src/%s has changed since the code here was compiled: run `make build-contracts`", path)
		}
	}
}
